package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/harness/harness-docker-runner/engine/spec"
	rerrors "github.com/harness/harness-docker-runner/errors"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
)

// Cross-workspace state sharing (IAC-11273) delivers a bundle of producer outputs to a plugin step
// as a file. The manager attaches the bundle to the step's files list; the runner owns where the
// bytes land and for how long, because the plugin reads the file by path and then removes it.
const (
	// SharedStateBundleFileName is the base name the manager gives the bundle file. It is the only
	// signal the runner uses to tell a bundle from any other step file.
	SharedStateBundleFileName = "shared-state-bundle.json"
	// SharedStateBundlePathEnv names the file the plugin reads. The runner always sets it to the
	// file it materialized, overriding whatever the manager sent.
	SharedStateBundlePathEnv = "PLUGIN_SHARED_STATE_BUNDLE_PATH"
	// SharedStateBundleSHA256Env carries the expected hex digest of the file bytes. The manager
	// sets it; the runner checks it but never recomputes or rewrites it.
	SharedStateBundleSHA256Env = "PLUGIN_SHARED_STATE_BUNDLE_SHA256"
	// SharedStateBundleCapability is advertised by the health endpoint when this runner can
	// deliver bundle files, so the manager can fail closed against older runners.
	SharedStateBundleCapability = "shared-state-bundle-file/v1"

	sharedStateBundleMode uint32 = 0400
	// Below the stage workspace: <workspace>/.iacm/shared-state/<unique>/shared-state-bundle.json.
	// The unique directory is created by os.MkdirTemp, so concurrent steps and retries of the same
	// step can never collide, and removing it never touches another step's file.
	sharedStateBundleParent = ".iacm/shared-state"
	sharedStateBundleDirTpl = "step-"
)

// SharedStateBundleDeliverable reports whether a runner on goos can deliver bundle files. Windows
// cannot enforce the 0400 mode the contract requires, so it refuses rather than weaken it.
func SharedStateBundleDeliverable(goos string) bool {
	return goos != "windows"
}

// IsSharedStateBundleFile reports whether f is a bundle file attached by the manager.
func IsSharedStateBundleFile(f *spec.File) bool {
	if f == nil || f.IsDir || f.Path == "" {
		return false
	}
	p := strings.ReplaceAll(f.Path, `\`, "/")
	return p[strings.LastIndex(p, "/")+1:] == SharedStateBundleFileName
}

func splitSharedStateBundleFiles(files []*spec.File) (bundles, others []*spec.File) {
	for _, f := range files {
		if IsSharedStateBundleFile(f) {
			bundles = append(bundles, f)
		} else {
			others = append(others, f)
		}
	}
	return bundles, others
}

// ValidateSharedStateBundle checks, before a step starts, that the step's bundle file (if any) can
// be delivered unchanged. It never inspects or logs the bundle bytes; only the digests it compares.
// A step without a bundle file passes: sharing is opt in per step.
func ValidateSharedStateBundle(goos string, files []*spec.File, envs map[string]string) error {
	bundles, _ := splitSharedStateBundleFiles(files)
	if len(bundles) == 0 {
		return nil
	}
	if !SharedStateBundleDeliverable(goos) {
		return &rerrors.BadRequestError{Msg: fmt.Sprintf(
			"cannot deliver %s: runner platform %q cannot enforce file mode %04o", SharedStateBundleFileName, goos, sharedStateBundleMode)}
	}
	if len(bundles) > 1 {
		return &rerrors.BadRequestError{Msg: fmt.Sprintf(
			"cannot deliver %s: step has %d bundle files, expected exactly one", SharedStateBundleFileName, len(bundles))}
	}
	bundle := bundles[0]
	if bundle.Mode != sharedStateBundleMode {
		return &rerrors.BadRequestError{Msg: fmt.Sprintf(
			"cannot deliver %s: file mode is %04o, expected %04o", SharedStateBundleFileName, bundle.Mode, sharedStateBundleMode)}
	}
	if bundle.Data == "" {
		return &rerrors.BadRequestError{Msg: fmt.Sprintf("cannot deliver %s: file is empty", SharedStateBundleFileName)}
	}
	want := envs[SharedStateBundleSHA256Env]
	if want == "" {
		return &rerrors.BadRequestError{Msg: fmt.Sprintf(
			"cannot deliver %s: %s is not set", SharedStateBundleFileName, SharedStateBundleSHA256Env)}
	}
	if got := sharedStateBundleDigest(bundle.Data); !strings.EqualFold(got, want) {
		return &rerrors.BadRequestError{Msg: fmt.Sprintf(
			"cannot deliver %s: sha256 of the delivered bytes is %s but %s is %s",
			SharedStateBundleFileName, got, SharedStateBundleSHA256Env, want)}
	}
	return nil
}

func sharedStateBundleDigest(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

// materializeSharedStateBundle writes the step's bundle file, if it has one, into a fresh unique
// directory under root with mode 0400, removes it from step.Files (the generic file writer would
// neither create the parent directory nor skip an existing path), and points the step's path
// variable at it. The returned cleanup removes the unique directory and is safe to call more than
// once. stepPath converts the host path to the path the step process sees.
//
// owner, when set, is the uid:gid the step runs as; the directory and file are chowned to it so a
// rootless step container can read and delete the file (see resolveStepOwner).
func materializeSharedStateBundle(goos, root string, step *spec.Step, stepPath func(string) string, owner *stepOwner) (func(), error) {
	noop := func() {}
	bundles, others := splitSharedStateBundleFiles(step.Files)
	if len(bundles) == 0 {
		return noop, nil
	}
	if err := ValidateSharedStateBundle(goos, bundles, step.Envs); err != nil {
		return noop, err
	}
	if root == "" {
		return noop, &rerrors.BadRequestError{Msg: fmt.Sprintf(
			"cannot deliver %s: step has no workspace directory", SharedStateBundleFileName)}
	}
	bundle := bundles[0]

	parent := filepath.Join(root, filepath.FromSlash(sharedStateBundleParent))
	if err := os.MkdirAll(parent, 0700); err != nil { // nolint:gomnd
		return noop, errors.Wrap(err, "failed to create the shared state bundle directory")
	}
	// A rootless step must traverse the parents to reach its own directory. They only hold
	// randomly named children, so execute-only access reveals nothing.
	for _, d := range []string{parent, filepath.Dir(parent)} {
		if err := os.Chmod(d, 0711); err != nil { // nolint:gomnd
			return noop, errors.Wrap(err, "failed to set permissions on the shared state bundle parent directory")
		}
	}
	dir, err := os.MkdirTemp(parent, sharedStateBundleDirTpl)
	if err != nil {
		return noop, errors.Wrap(err, "failed to create a unique shared state bundle directory")
	}
	cleanup := func() { removeSharedStateBundleDir(dir) }

	path := filepath.Join(dir, SharedStateBundleFileName)
	if err := writeSharedStateBundle(path, bundle.Data); err != nil {
		cleanup()
		return noop, err
	}
	// chown after writing: the directory is only reachable by the runner until the file is final.
	if err := chownSharedStateBundle(step.ID, owner, dir, path); err != nil {
		cleanup()
		return noop, err
	}

	step.Files = others
	if step.Envs == nil {
		step.Envs = make(map[string]string)
	}
	step.Envs[SharedStateBundlePathEnv] = stepPath(path)

	logrus.WithField("step_id", step.ID).
		WithField("path", path).
		WithField("size_bytes", len(bundle.Data)).
		WithField("sha256", step.Envs[SharedStateBundleSHA256Env]).
		Infoln("delivered shared state bundle file")
	return cleanup, nil
}

// writeSharedStateBundle creates path exclusively with mode 0400 (so it is never readable by more
// than the owner, even briefly) and writes data unchanged.
func writeSharedStateBundle(path, data string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(sharedStateBundleMode))
	if err != nil {
		return errors.Wrap(err, "failed to create the shared state bundle file")
	}
	if _, err := file.WriteString(data); err != nil {
		_ = file.Close()
		return errors.Wrap(err, "failed to write the shared state bundle file")
	}
	if err := file.Close(); err != nil {
		return errors.Wrap(err, "failed to close the shared state bundle file")
	}
	// the process umask can only remove bits, but make the final mode explicit.
	if err := os.Chmod(path, os.FileMode(sharedStateBundleMode)); err != nil {
		return errors.Wrap(err, "failed to set permissions on the shared state bundle file")
	}
	return nil
}

func removeSharedStateBundleDir(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		// the file holds other workspaces' outputs, so say loudly that it is still there.
		logrus.WithError(err).WithField("path", dir).Errorln("could not remove shared state bundle directory")
	}
}

// stepOwner is the uid:gid a step container runs as.
type stepOwner struct {
	uid, gid int
}

// resolveStepOwner returns the owner for the step's bundle: the step's user setting, else the image
// Config.User (from imageUser, which pulls the image first if needed). It returns nil when the step runs as
// the image default root or when the user cannot be resolved to numbers; the latter is logged
// because the file then keeps the runner's ownership and a rootless step cannot read it.
// Accepted forms are "uid" and "uid:gid"; a bare uid uses the same number as gid. A name cannot be
// resolved without the image's /etc/passwd, so "name" and "name:group" fall back.
func resolveStepOwner(ctx context.Context, step *spec.Step, output io.Writer, imageUser func(context.Context, *spec.Step, io.Writer) (string, error)) *stepOwner {
	user, source := step.User, "step user"
	if user == "" && step.Image != "" && imageUser != nil {
		var err error
		if user, err = imageUser(ctx, step, output); err != nil {
			logrus.WithError(err).WithField("step_id", step.ID).
				Warnln("could not inspect the image user; shared state bundle keeps the runner's ownership")
			return nil
		}
		source = "image Config.User"
	}
	if user == "" {
		return nil
	}
	userPart, groupPart, hasGroup := strings.Cut(user, ":")
	uid, err := strconv.ParseUint(userPart, 10, 31)
	if err != nil {
		logrus.WithField("step_id", step.ID).WithField("user", user).WithField("source", source).
			Warnln("user is not numeric and cannot be resolved without the image's /etc/passwd; shared state bundle keeps the runner's ownership")
		return nil
	}
	gid := uid
	if hasGroup {
		if g, err := strconv.ParseUint(groupPart, 10, 31); err == nil {
			gid = g
		}
	}
	return &stepOwner{uid: int(uid), gid: int(gid)}
}

// chownSharedStateBundle hands dir and path to owner. Changing ownership needs root or CAP_CHOWN; a
// runner without it logs the failure and leaves the runner's ownership, which still works for a
// step running as the runner's own uid. The file contents are never logged.
func chownSharedStateBundle(stepID string, owner *stepOwner, dir, path string) error {
	if owner == nil || (owner.uid == os.Getuid() && owner.gid == os.Getgid()) {
		return nil
	}
	for _, p := range []string{dir, path} {
		if err := os.Chown(p, owner.uid, owner.gid); err != nil {
			if errors.Is(err, syscall.EPERM) {
				logrus.WithError(err).WithField("step_id", stepID).WithField("uid", owner.uid).WithField("gid", owner.gid).
					Errorln("runner lacks root or CAP_CHOWN; shared state bundle keeps the runner's ownership and a rootless step cannot read it")
				return nil
			}
			return errors.Wrap(err, "failed to change the owner of the shared state bundle")
		}
	}
	return nil
}

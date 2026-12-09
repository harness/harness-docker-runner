package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/harness/harness-docker-runner/engine/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveStepOwner(t *testing.T) {
	image := func(user string, err error) func(context.Context, *spec.Step, io.Writer) (string, error) {
		return func(context.Context, *spec.Step, io.Writer) (string, error) { return user, err }
	}
	tests := []struct {
		name      string
		user      string
		imageName string
		imageUser func(context.Context, *spec.Step, io.Writer) (string, error)
		want      *stepOwner
	}{
		{name: "step uid", user: "1000", want: &stepOwner{1000, 1000}},
		{name: "step uid and gid", user: "1000:2000", want: &stepOwner{1000, 2000}},
		{name: "step user wins over image user", user: "1000", imageName: "img", imageUser: image("2000", nil), want: &stepOwner{1000, 1000}},
		{name: "image uid", imageName: "img", imageUser: image("1001:1002", nil), want: &stepOwner{1001, 1002}},
		{name: "uid with named group", user: "1000:users", want: &stepOwner{1000, 1000}},
		{name: "named user cannot be resolved", user: "plugin"},
		{name: "named user and group cannot be resolved", user: "plugin:plugin"},
		{name: "image sets no user", imageName: "img", imageUser: image("", nil)},
		{name: "image inspect fails", imageName: "img", imageUser: image("", errors.New("no such image"))},
		{name: "no image inspector", imageName: "img"},
		{name: "negative uid", user: "-1"},
		{name: "no user and no image"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			step := &spec.Step{ID: "step-1", User: tt.user, Image: tt.imageName}
			assert.Equal(t, tt.want, resolveStepOwner(context.Background(), step, io.Discard, tt.imageUser))
		})
	}
}

func TestMaterializeSharedStateBundleOwner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes and owners are not enforced on windows")
	}
	self := &stepOwner{uid: os.Getuid(), gid: os.Getgid()}
	rootless := &stepOwner{uid: 1000, gid: 1000}
	isRoot := os.Getuid() == 0

	tests := []struct {
		name      string
		owner     *stepOwner
		needsRoot bool
		wantOwner *stepOwner // nil means the runner's own uid:gid
	}{
		{name: "no owner keeps the runner's ownership"},
		{name: "owner is the runner's uid", owner: self},
		{name: "rootless uid 1000 owns the file", owner: rootless, needsRoot: true, wantOwner: rootless},
		{name: "runner without CAP_CHOWN keeps its ownership", owner: rootless, wantOwner: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.needsRoot && !isRoot {
				t.Skip("changing the owner to another uid needs root or CAP_CHOWN")
			}
			if tt.name == "runner without CAP_CHOWN keeps its ownership" && (isRoot || os.Getuid() == rootless.uid) {
				t.Skip("needs a runner that cannot chown to uid 1000")
			}
			fixture := loadBundleFixture(t, "bundle-basic")
			workspace := t.TempDir()
			// t.TempDir's parent is 0700; a step running as another uid must reach the workspace.
			require.NoError(t, os.Chmod(filepath.Dir(workspace), 0755))
			step := bundleStep("step-1", workspace, fixture)

			cleanup, err := materializeSharedStateBundle("linux", workspace, step, identityPath, tt.owner)
			require.NoError(t, err)
			defer cleanup()

			path := step.Envs[SharedStateBundlePathEnv]
			want := tt.wantOwner
			if want == nil {
				want = self
			}
			for _, p := range []string{filepath.Dir(path), path} {
				info, err := os.Stat(p)
				require.NoError(t, err)
				st := info.Sys().(*syscall.Stat_t)
				assert.Equal(t, *want, stepOwner{uid: int(st.Uid), gid: int(st.Gid)}, p)
			}
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0400), info.Mode().Perm())
			dirInfo, err := os.Stat(filepath.Dir(path))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0700), dirInfo.Mode().Perm())

			// Prove the step's uid can read the file and delete it, by running as that uid.
			if isRoot && tt.owner == rootless {
				asUser := func(name string, args ...string) ([]byte, error) {
					cmd := exec.Command(name, args...)
					cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(rootless.uid), Gid: uint32(rootless.gid)}}
					return cmd.CombinedOutput()
				}
				out, err := asUser("cat", path)
				require.NoError(t, err, string(out))
				assert.Equal(t, fixture.data, string(out))
				out, err = asUser("rm", path)
				require.NoError(t, err, string(out))
				_, err = os.Stat(path)
				assert.True(t, os.IsNotExist(err))
			}
			if *want == *self {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, fixture.data, string(data))
				require.NoError(t, os.Remove(path))
				_, err = os.Stat(path)
				assert.True(t, os.IsNotExist(err))
			}
		})
	}
}

// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package engine

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	osruntime "runtime"
	"strings"
	"sync"

	"github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/harness-docker-runner/engine/docker"
	"github.com/harness/harness-docker-runner/engine/exec"
	"github.com/harness/harness-docker-runner/engine/spec"
	"github.com/harness/harness-docker-runner/logger"
	"github.com/pkg/errors"
)

const (
	DockerSockVolName  = "_docker"
	DockerSockUnixPath = "/var/run/docker.sock"
	DockerSockWinPath  = `\\.\pipe\docker_engine`
	trueValue          = "true"
	HARNESS_WORKSPACE  = "HARNESS_WORKSPACE"
)

type Engine struct {
	pipelineConfig *spec.PipelineConfig
	docker         *docker.Docker
	mu             sync.Mutex
	// imageUser returns the step image's Config.User, pulling the image first when needed.
	imageUser func(ctx context.Context, step *spec.Step, output io.Writer) (string, error)
	// runContainer runs a step that has an image. It is a field so tests can stand in for docker.
	runContainer func(ctx context.Context, cfg *spec.PipelineConfig, step *spec.Step, output io.Writer, capture *spec.OutputCapture) (*runtime.State, error)
}

func NewEnv(opts docker.Opts) (*Engine, error) {
	d, err := docker.NewEnv(opts)
	if err != nil {
		return nil, err
	}
	return &Engine{
		pipelineConfig: &spec.PipelineConfig{},
		docker:         d,
		runContainer:   d.Run,
		imageUser:      d.ImageUser,
	}, nil
}

func (e *Engine) Setup(ctx context.Context, pipelineConfig *spec.PipelineConfig) error {
	// create global files and folders
	if err := createFiles(pipelineConfig.Files); err != nil {
		return err
	}
	// create volumes
	for _, vol := range pipelineConfig.Volumes {
		if vol != nil && vol.HostPath != nil {
			path := vol.HostPath.Path
			vol.HostPath.Path = pathConverter(path)

			if _, err := os.Stat(path); err == nil {
				continue
			}

			if err := os.MkdirAll(path, 0777); err != nil { // nolint:gomnd
				return errors.Wrap(err,
					fmt.Sprintf("failed to create directory for host volume path: %s", path))
			}
			if err := os.Chmod(path, 0777); err != nil {
				logger.FromContext(ctx).WithError(err).Errorln("Error while giving permissions to path " + path)
			}
		}
	}

	e.mu.Lock()
	e.pipelineConfig = pipelineConfig
	e.mu.Unlock()
	// required to support m1 where docker isn't installed.
	if e.pipelineConfig.EnableDockerSetup == nil || *e.pipelineConfig.EnableDockerSetup {
		return e.docker.Setup(ctx, pipelineConfig)
	}
	return nil
}

func (e *Engine) Destroy(ctx context.Context) error {
	e.mu.Lock()
	cfg := e.pipelineConfig
	e.mu.Unlock()

	return e.docker.Destroy(ctx, cfg)
}

func (e *Engine) Run(ctx context.Context, step *spec.Step, output io.Writer, capture *spec.OutputCapture) (*runtime.State, error) {
	e.mu.Lock()
	cfg := e.pipelineConfig
	e.mu.Unlock()

	step.Envs = stepEnvs(step.Image == "", os.Environ(), cfg.Envs, step.Envs, hostProxyEnvs)

	// A step with an image runs inside a container, which on windows only ever
	// exposes a C drive, so it needs the container's view of the paths it is
	// given. A step without one runs straight on the host and keeps host paths.
	stepPath := pathConverter
	if step.Image != "" {
		stepPath = ToContainerPath
	}
	hostWorkspace := step.WorkingDir
	step.WorkingDir = stepPath(step.WorkingDir)
	step.Envs[HARNESS_WORKSPACE] = step.WorkingDir

	// A shared state bundle file is written to a fresh directory in the stage workspace and removed
	// when the step ends, whether it succeeded, failed or was canceled.
	cleanupBundle, err := materializeSharedStateBundle(osruntime.GOOS, hostWorkspace, step, stepPath, e.stepOwner(ctx, step, output))
	if err != nil {
		return nil, err
	}
	defer cleanupBundle()

	// create files or folders specific to the step
	if err := createFiles(step.Files); err != nil {
		return nil, err
	}

	for _, vol := range step.Volumes {
		vol.Path = stepPath(vol.Path)
	}

	if step.Image != "" {
		return e.runContainer(ctx, cfg, step, output, capture)
	}

	return exec.Run(ctx, step, output, capture)
}

// stepOwner returns the uid:gid the step runs as, but only for a step that carries a bundle file.
func (e *Engine) stepOwner(ctx context.Context, step *spec.Step, output io.Writer) *stepOwner {
	if bundles, _ := splitSharedStateBundleFiles(step.Files); len(bundles) == 0 {
		return nil
	}
	return resolveStepOwner(ctx, step, output, e.imageUser)
}

// stepEnvs builds the environment of a step from the stage envs and the step
// envs, which win. A step that runs on the host also starts from environ, the
// runner process environment. Every step then gets the proxy variables of
// proxyEnvs that the stage and the step leave unset.
func stepEnvs(isHostStep bool, environ []string, stageEnvs, envs, proxyEnvs map[string]string) map[string]string {
	merged := make(map[string]string)
	if isHostStep {
		// Set parent process envs in case step is executed directly on the VM.
		// This sets the PATH environment variable (in case it is set on parent process) on sub-process executing the step.
		// Proxy variables are skipped: stage setup writes pipeline proxy values into the
		// process environment, so they come from proxyEnvs, captured at startup.
		for _, e := range environ {
			if i := strings.Index(e, "="); i >= 0 && !isProxyEnv(e[:i]) {
				merged[e[:i]] = e[i+1:]
			}
		}
	}
	for k, v := range stageEnvs {
		merged[k] = v
	}
	for k, v := range envs {
		merged[k] = v
	}
	fillProxyEnvs(merged, proxyEnvs)
	return merged
}

func createFiles(paths []*spec.File) error {
	for _, f := range paths {
		if f.Path == "" {
			continue
		}

		path := f.Path
		if _, err := os.Stat(path); err == nil {
			continue
		}

		if f.IsDir {
			// create a folder
			if err := os.MkdirAll(path, fs.FileMode(f.Mode)); err != nil {
				return errors.Wrap(err,
					fmt.Sprintf("failed to create directory for host path: %s", path))
			}

			continue
		}

		// create a file
		file, err := os.Create(path)
		if err != nil {
			return errors.Wrap(err,
				fmt.Sprintf("failed to create file for host path: %s", path))
		}

		if _, err = file.WriteString(f.Data); err != nil {
			_ = file.Close()
			return errors.Wrap(err,
				fmt.Sprintf("failed to write file for host path: %s", path))
		}

		_ = file.Close()

		if err = os.Chmod(path, fs.FileMode(f.Mode)); err != nil {
			return errors.Wrap(err,
				fmt.Sprintf("failed to change permissions for file on host path: %s", path))
		}
	}
	return nil
}

func pathConverter(path string) string {
	if osruntime.GOOS == "windows" {
		return toWindowsDrive(path)
	}
	return path
}

// ToContainerPath converts a path that a container will see: a bind mount
// target, the container's working directory, or a path handed to the process
// running inside it. A windows container only ever exposes a C drive, so unlike
// pathConverter any other drive letter is replaced rather than kept. These paths
// are derived from host paths that follow WORKING_DIR, so with WORKING_DIR on
// D:\Temp docker otherwise refuses to create the container, reporting
// "hcs::CreateComputeSystem ... The parameter is incorrect." (CI-24226).
func ToContainerPath(path string) string {
	if osruntime.GOOS == "windows" {
		return toWindowsContainerDrive(path)
	}
	return path
}

// helper function converts the path to a valid windows
// path, including the default C drive.
func toWindowsDrive(s string) string {
	if matchDockerSockPath(s) {
		return s
	}
	if len(s) >= 2 && (s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z') && s[1] == ':' {
		return toWindowsPath(s)
	}
	return "C:" + toWindowsPath(s)
}

// helper function moves a windows path onto the C drive, the only drive a
// windows container exposes. Counterpart to toWindowsDrive, which keeps the
// drive letter it is given; that always leaves a drive letter to replace here.
func toWindowsContainerDrive(s string) string {
	converted := toWindowsDrive(s)
	if matchDockerSockPath(converted) {
		return converted
	}
	return "C:" + converted[2:]
}

// helper function converts the path to a valid windows
// path, replacing backslashes with forward slashes.
func toWindowsPath(s string) string {
	return strings.Replace(s, "/", "\\", -1)
}

func matchDockerSockPath(s string) bool {
	if s == DockerSockWinPath || s == DockerSockUnixPath {
		return true
	}
	return false
}

func (e *Engine) IsFeatureFlagEnabled(featureFlagName string) bool {
	if e.pipelineConfig == nil || e.pipelineConfig.Envs == nil {
		return false
	}
	val, ok := e.pipelineConfig.Envs[featureFlagName]
	return ok && val == trueValue
}

func (e *Engine) GetPipelineEnv(key string) (string, bool) {
	if e == nil || e.pipelineConfig == nil || e.pipelineConfig.Envs == nil {
		return "", false
	}
	val, ok := e.pipelineConfig.Envs[key]
	return val, ok
}

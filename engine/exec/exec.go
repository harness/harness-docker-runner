// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package exec

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"

	"github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/harness-docker-runner/engine/spec"
)

func Run(ctx context.Context, step *spec.Step, output io.Writer, capture *spec.OutputCapture, onStart ...func(*os.Process)) (*runtime.State, error) {
	if len(step.Entrypoint) == 0 {
		return nil, errors.New("step entrypoint cannot be empty")
	}

	cmdArgs := step.Entrypoint[1:]
	cmdArgs = append(cmdArgs, step.Command...)

	cmd := exec.Command(step.Entrypoint[0], cmdArgs...) //nolint:gosec
	cmd.Dir = step.WorkingDir
	cmd.Env = toEnv(step.Envs)

	cmd.Stdout = output
	cmd.Stderr = output
	if capture != nil {
		if capture.Stdout != nil {
			cmd.Stdout = io.MultiWriter(output, capture.Stdout)
		}
		if capture.Stderr != nil {
			cmd.Stderr = io.MultiWriter(output, capture.Stderr)
		}
	}

	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if len(onStart) > 0 && onStart[0] != nil {
		onStart[0](cmd.Process)
	}

	err := cmd.Wait()
	if err == nil {
		return &runtime.State{ExitCode: 0, Exited: true}, nil
	}

	if exitErr, ok := err.(*exec.ExitError); ok {
		return &runtime.State{ExitCode: exitErr.ExitCode(), Exited: true}, nil
	}
	return nil, err
}

// helper function that converts a key value map of
// environment variables to a string slice in key=value
// format.
func toEnv(env map[string]string) []string {
	var envs []string
	for k, v := range env {
		if v != "" {
			envs = append(envs, k+"="+v)
		}
	}
	return envs
}

// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	dockerimage "github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/harness/harness-docker-runner/engine/spec"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type notFoundError struct{}

func (notFoundError) Error() string { return "no such image" }
func (notFoundError) NotFound()     {}

// fakeImageClient is a docker client holding a set of local images. Pulling adds the image.
type fakeImageClient struct {
	client.APIClient
	local      map[string]string // image -> Config.User
	remote     map[string]string
	pulls      []string
	pullAuths  []string
	pullErr    error
	containers int
}

func (f *fakeImageClient) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (dockerimage.InspectResponse, error) {
	user, ok := f.local[ref]
	if !ok {
		return dockerimage.InspectResponse{}, notFoundError{}
	}
	return dockerimage.InspectResponse{Config: &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{User: user}}}, nil
}

func (f *fakeImageClient) ImagePull(_ context.Context, ref string, opts dockerimage.PullOptions) (io.ReadCloser, error) {
	f.pulls = append(f.pulls, ref)
	f.pullAuths = append(f.pullAuths, opts.RegistryAuth)
	if f.pullErr != nil {
		return nil, f.pullErr
	}
	f.local[ref] = f.remote[ref]
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeImageClient) ContainerCreate(context.Context, *container.Config, *container.HostConfig, *network.NetworkingConfig, *ocispec.Platform, string) (container.CreateResponse, error) {
	f.containers++
	return container.CreateResponse{}, nil
}

func TestImageUser(t *testing.T) {
	const img = "plugin:1.0"
	tests := []struct {
		name         string
		pull         spec.PullPolicy
		image        string
		local        map[string]string
		pullErr      error
		wantUser     string
		wantErr      bool
		wantPulls    int
		wantPullPlcy spec.PullPolicy
	}{
		{name: "cold cache pulls then reads the user", image: img, wantUser: "1000", wantPulls: 1, wantPullPlcy: spec.PullIfNotExists},
		{name: "local image is not pulled", image: img, local: map[string]string{img: "1000"}, wantUser: "1000", wantPullPlcy: spec.PullDefault},
		{name: "always pulls even when local", image: img, pull: spec.PullAlways, local: map[string]string{img: "1000"}, wantUser: "1000", wantPulls: 1, wantPullPlcy: spec.PullIfNotExists},
		{name: "latest pulls even when local", image: "plugin:latest", local: map[string]string{"plugin:latest": "1000"}, wantUser: "1000", wantPulls: 1, wantPullPlcy: spec.PullIfNotExists},
		{name: "never does not pull a missing image", image: img, pull: spec.PullNever, wantErr: true, wantPullPlcy: spec.PullNever},
		{name: "pull failure is returned", image: img, pullErr: errors.New("denied"), wantErr: true, wantPulls: 1, wantPullPlcy: spec.PullDefault},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeImageClient{local: map[string]string{}, remote: map[string]string{tt.image: "1000"}, pullErr: tt.pullErr}
			for k, v := range tt.local {
				fake.local[k] = v
			}
			e := New(fake, Opts{HidePull: true})
			step := &spec.Step{Image: tt.image, Pull: tt.pull, Auth: &spec.Auth{Username: "u", Password: "p"}}

			user, err := e.ImageUser(context.Background(), step, io.Discard)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantUser, user)
			assert.Len(t, fake.pulls, tt.wantPulls)
			for _, auth := range fake.pullAuths {
				assert.NotEmpty(t, auth, "the step's registry auth is used for the pull")
			}
			assert.Equal(t, tt.wantPullPlcy, step.Pull)
		})
	}
}

// A cold-cache step is pulled once for the user lookup and not again when the container is created.
func TestImageUserThenCreatePullsOnce(t *testing.T) {
	for _, image := range []string{"plugin:1.0", "plugin:latest"} {
		t.Run(image, func(t *testing.T) {
			fake := &fakeImageClient{local: map[string]string{}, remote: map[string]string{image: "1000"}}
			e := New(fake, Opts{HidePull: true})
			step := &spec.Step{ID: "step-1", Image: image}

			user, err := e.ImageUser(context.Background(), step, io.Discard)
			require.NoError(t, err)
			assert.Equal(t, "1000", user)
			require.NoError(t, e.create(context.Background(), &spec.PipelineConfig{}, step, io.Discard))

			assert.Equal(t, []string{image}, fake.pulls)
			assert.Equal(t, 1, fake.containers)
		})
	}
}

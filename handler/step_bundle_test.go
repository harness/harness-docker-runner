package handler

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/harness/harness-docker-runner/api"
	"github.com/harness/harness-docker-runner/config"
	"github.com/harness/harness-docker-runner/engine"
	"github.com/harness/harness-docker-runner/engine/spec"
	"github.com/harness/harness-docker-runner/executor"
	"github.com/harness/harness-docker-runner/pipeline"
	tiCfg "github.com/harness/lite-engine/ti/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testBundle = `{"schema_version":1,"producers":[]}`

func testBundleDigest() string {
	sum := sha256.Sum256([]byte(testBundle))
	return hex.EncodeToString(sum[:])
}

func bundleStepConfig(mutate func(*api.StartStepRequestConfig)) *api.StartStepRequestConfig {
	s := &api.StartStepRequestConfig{
		Image:   "plugin:latest",
		Envs:    map[string]string{engine.SharedStateBundleSHA256Env: testBundleDigest()},
		Files:   []*spec.File{{Path: "/harness/" + engine.SharedStateBundleFileName, Mode: 0400, Data: testBundle}},
		Volumes: []*spec.VolumeMount{{Name: "harness", Path: "/tmp/harness-stage1"}},
	}
	if mutate != nil {
		mutate(s)
	}
	return s
}

func TestValidateSharedStateBundleDelivery(t *testing.T) {
	tests := []struct {
		name    string
		goos    string
		mutate  func(*api.StartStepRequestConfig)
		wantErr string
	}{
		{name: "container step mounting the workspace", goos: "linux"},
		{name: "workspace mount path is cleaned", goos: "linux", mutate: func(s *api.StartStepRequestConfig) { s.Volumes[0].Path = "/tmp/harness-stage1/" }},
		{
			name:   "host step needs no mount",
			goos:   "linux",
			mutate: func(s *api.StartStepRequestConfig) { s.Image = ""; s.Volumes = nil },
		},
		{
			name:   "step without a bundle is untouched, even on windows",
			goos:   "windows",
			mutate: func(s *api.StartStepRequestConfig) { s.Files = nil; s.Volumes = nil },
		},
		{name: "windows runner", goos: "windows", wantErr: "cannot enforce file mode"},
		{
			name: "container step does not mount the workspace",
			goos: "linux",
			mutate: func(s *api.StartStepRequestConfig) {
				s.Volumes = []*spec.VolumeMount{{Name: "_engine", Path: "/tmp/engine"}, nil}
			},
			wantErr: "does not mount the stage workspace /tmp/harness-stage1",
		},
		{
			name: "wrong digest",
			goos: "linux",
			mutate: func(s *api.StartStepRequestConfig) {
				s.Envs[engine.SharedStateBundleSHA256Env] = strings.Repeat("0", 64)
			},
			wantErr: "sha256 of the delivered bytes",
		},
		{
			name:    "wrong mode",
			goos:    "linux",
			mutate:  func(s *api.StartStepRequestConfig) { s.Files[0].Mode = 0644 },
			wantErr: "file mode is 0644",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSharedStateBundleDelivery(bundleStepConfig(tt.mutate), "/tmp/harness-stage1", tt.goos)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), testBundle)
		})
	}
}

func TestCapabilities(t *testing.T) {
	tests := []struct {
		goos string
		want []string
	}{
		{goos: "linux", want: []string{engine.SharedStateBundleCapability}},
		{goos: "darwin", want: []string{engine.SharedStateBundleCapability}},
		{goos: "windows", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			assert.Equal(t, tt.want, capabilities(tt.goos))
		})
	}
}

func TestHealthResponseCapabilitiesJSON(t *testing.T) {
	tests := []struct {
		name string
		resp api.HealthResponse
		want string
	}{
		{name: "advertised", resp: api.HealthResponse{Capabilities: []string{engine.SharedStateBundleCapability}}, want: `"capabilities":["shared-state-bundle-file/v1"]`},
		{name: "omitted when empty so old callers see the old shape", resp: api.HealthResponse{}, want: `"ok":false}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := json.Marshal(tt.resp)
			require.NoError(t, err)
			assert.Contains(t, string(out), tt.want)
		})
	}
}

// A bundle step the runner cannot deliver is refused with a 400 before the step starts. The stage
// has no step executor, so reaching StartStep would panic.
func TestHandleStartStepRejectsUndeliverableBundle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("covered by TestValidateSharedStateBundleDelivery")
	}
	stageID := "bundle-reject-stage"
	state := pipeline.NewState()
	state.Set([]*spec.Volume{{HostPath: &spec.VolumeHostPath{Name: "harness", Path: "/tmp/harness-stage1"}}}, nil, api.LogConfig{}, tiCfg.Cfg{}, "net", false)
	require.NoError(t, executor.GetExecutor().Add(stageID, &executor.StageData{State: state}))
	defer executor.GetExecutor().Remove(stageID) // nolint:errcheck

	tests := []struct {
		name    string
		mutate  func(*api.StartStepRequestConfig)
		wantErr string
	}{
		{name: "wrong digest", mutate: func(s *api.StartStepRequestConfig) {
			s.Envs[engine.SharedStateBundleSHA256Env] = strings.Repeat("0", 64)
		}, wantErr: "sha256"},
		{name: "wrong mode", mutate: func(s *api.StartStepRequestConfig) { s.Files[0].Mode = 0644 }, wantErr: "file mode is 0644"},
		{name: "workspace not mounted", mutate: func(s *api.StartStepRequestConfig) { s.Volumes = nil }, wantErr: "does not mount the stage workspace"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := bundleStepConfig(tt.mutate)
			cfg.ID = "step-1"
			body, err := json.Marshal(api.StartStepRequest{StageRuntimeID: stageID, StartStepRequestConfig: *cfg})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/step", bytes.NewReader(body))
			rec := httptest.NewRecorder()

			HandleStartStep(&config.Config{}).ServeHTTP(rec, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), tt.wantErr)
			assert.NotContains(t, rec.Body.String(), testBundle)
		})
	}
}

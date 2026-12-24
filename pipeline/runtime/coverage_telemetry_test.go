// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/harness/harness-docker-runner/api"
	"github.com/harness/harness-docker-runner/engine/spec"
	"github.com/harness/harness-docker-runner/pipeline"
	"github.com/harness/ti-client/types"
	"github.com/stretchr/testify/require"
)

func TestStartStepPollCarriesCoverageTelemetryWrittenToEnvPath(t *testing.T) {
	if err := os.MkdirAll(pipeline.GetSharedVolPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	id := "coverage-start-present"
	markerPath := pipeline.GetSharedVolPath() + "/" + id + "-coverage-telemetry.json"
	t.Cleanup(func() { _ = os.Remove(markerPath) })
	marker := `{"uploaded":true,"targets":[{"provider":"github","owner":"acme","identifier":"app","commit":"abc123","report_count":2,"uploaded_at":1700000000000}]}`
	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Name:                      "coverage",
			WorkingDir:                t.TempDir(),
			Envs:                      map[string]string{"MARKER": marker},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{`printf %s "$MARKER" > "$HARNESS_COVERAGE_TELEMETRY_FILE"`},
			},
		},
	}

	resp := startAndPoll(t, req)
	output, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(output, &envelope); err != nil {
		t.Fatal(err)
	}
	var telemetry map[string]json.RawMessage
	if err := json.Unmarshal(envelope["telemetry"], &telemetry); err != nil {
		t.Fatalf("telemetry missing from response %s: %v", output, err)
	}
	rawCoverage, ok := telemetry["coverage_data"]
	if !ok {
		t.Fatalf("coverage_data missing from local runner response: %s", output)
	}
	var coverage struct {
		Uploaded bool `json:"uploaded"`
		Targets  []struct {
			Commit      string `json:"commit"`
			ReportCount int    `json:"report_count"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(rawCoverage, &coverage); err != nil {
		t.Fatal(err)
	}
	if !coverage.Uploaded || len(coverage.Targets) != 1 || coverage.Targets[0].Commit != "abc123" ||
		coverage.Targets[0].ReportCount != 2 {
		t.Fatalf("unexpected coverage payload: %s", rawCoverage)
	}
	if resp.Error != "" || resp.ExitCode != 0 {
		t.Fatalf("coverage step failed: %+v", resp)
	}
}

func TestCoverageTelemetryEnvIsInjectedForRunSteps(t *testing.T) {
	if err := os.MkdirAll(pipeline.GetSharedVolPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		run        api.RunConfig
		wantMarker bool
	}{
		{name: "run step", run: api.RunConfig{Entrypoint: []string{"/bin/sh", "-c"}, Command: []string{"true"}}, wantMarker: true},
		{name: "plugin step", run: api.RunConfig{Entrypoint: []string{"true"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &api.StartStepRequest{
				StartStepRequestConfig: api.StartStepRequestConfig{
					ID:                        "coverage-env",
					Kind:                      api.Run,
					Envs:                      map[string]string{},
					ShowScriptInExecutionLogs: hideScript(),
					Run:                       tc.run,
				},
			}

			_, _, _, _, _, _, err := executeRunStep(context.Background(), hostEngine(t), req, os.Stdout, newTestTiConfig("p", "s"), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := req.Envs["HARNESS_COVERAGE_TELEMETRY_FILE"] != ""; got != tc.wantMarker {
				t.Fatalf("HARNESS_COVERAGE_TELEMETRY_FILE injected = %v, want %v", got, tc.wantMarker)
			}
		})
	}
}

func TestSetCoverageTelemetryEnv(t *testing.T) {
	t.Run("removes a stale marker and sets the env", func(t *testing.T) {
		step := &spec.Step{ID: "coverage-stale"}
		path, ok := coverageTelemetryHostPath(step.ID)
		require.True(t, ok)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("stale"), 0o644))

		actualPath := setCoverageTelemetryEnv(step)

		require.Equal(t, path, actualPath)
		require.Equal(t, stepPath(step, path), step.Envs[coverageTelemetryEnv])
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err), "stale marker must be removed before the step starts")
	})

	t.Run("detached steps get no marker", func(t *testing.T) {
		step := &spec.Step{ID: "coverage-detached", Detach: true}
		require.Empty(t, setCoverageTelemetryEnv(step))
		require.NotContains(t, step.Envs, coverageTelemetryEnv)
	})

	t.Run("unsafe step IDs get no marker", func(t *testing.T) {
		step := &spec.Step{ID: "../coverage-escape"}
		require.Empty(t, setCoverageTelemetryEnv(step))
		require.NotContains(t, step.Envs, coverageTelemetryEnv)
	})
}

func TestFillCoverageTelemetry(t *testing.T) {
	const full = `{"uploaded":true,"targets":[` +
		`{"provider":"github","owner":"o","identifier":"r","commit":"a","report_count":3,"uploaded_at":42},` +
		`{"provider":"github","owner":"o","identifier":"r","commit":"b","report_count":1,"uploaded_at":43}]}`
	fullWant := types.CoverageMetaData{Uploaded: true, Targets: []types.CoverageTarget{
		{Provider: "github", Owner: "o", Identifier: "r", Commit: "a", ReportCount: 3, UploadedAt: 42},
		{Provider: "github", Owner: "o", Identifier: "r", Commit: "b", ReportCount: 1, UploadedAt: 43},
	}}

	for _, tc := range []struct {
		name string
		body string
		want types.CoverageMetaData
	}{
		{name: "full marker", body: full, want: fullWant},
		{
			name: "invalid counts are dropped",
			body: `{"uploaded":true,"targets":[{"commit":"zero","report_count":0},{"commit":"neg","report_count":-1},` +
				`{"commit":"huge","report_count":2147483648},{"commit":"ok","report_count":2}]}`,
			want: types.CoverageMetaData{Uploaded: true, Targets: []types.CoverageTarget{{Commit: "ok", ReportCount: 2}}},
		},
		{
			name: "marker uploaded flag is not trusted",
			body: `{"uploaded":false,"targets":[{"commit":"ok","report_count":1}]}`,
			want: types.CoverageMetaData{Uploaded: true, Targets: []types.CoverageTarget{{Commit: "ok", ReportCount: 1}}},
		},
		{name: "no targets", body: `{"uploaded":true}`},
		{name: "malformed json", body: "{"},
		{
			name: "larger than the size cap",
			body: `{"targets":[{"report_count":1,"provider":"` + strings.Repeat("a", maxCoverageMarkerBytes) + `"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "marker.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.body), 0o600))
			telemetry := &types.TelemetryData{}

			fillCoverageTelemetry(path, telemetry)

			require.Equal(t, tc.want, telemetry.CoverageMetaData)
			_, err := os.Stat(path)
			require.True(t, os.IsNotExist(err), "marker must be removed after it is read")
		})
	}

	t.Run("missing file", func(t *testing.T) {
		telemetry := &types.TelemetryData{}
		fillCoverageTelemetry(filepath.Join(t.TempDir(), "missing.json"), telemetry)
		require.Equal(t, types.CoverageMetaData{}, telemetry.CoverageMetaData)
	})

	t.Run("symlink is not followed", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real.json")
		require.NoError(t, os.WriteFile(target, []byte(full), 0o600))
		link := filepath.Join(dir, "marker.json")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		telemetry := &types.TelemetryData{}

		fillCoverageTelemetry(link, telemetry)

		require.Equal(t, types.CoverageMetaData{}, telemetry.CoverageMetaData)
	})
}

func TestCoverageTelemetryEnvIsInjectedForRunTestsV2Steps(t *testing.T) {
	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:         "coverage-run-tests-v2-env",
			Kind:       api.RunTestsV2,
			Envs:       map[string]string{},
			RunTestsV2: api.RunTestsV2Config{Entrypoint: []string{"/bin/sh", "-c"}},
		},
	}

	_, _, _, _, _, _, err := executeRunTestsV2Step(context.Background(), nil, req, io.Discard, nil, nil)
	require.Error(t, err, "an empty command should stop before executing the step")
	require.NotEmpty(t, req.Envs[coverageTelemetryEnv])
}

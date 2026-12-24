// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/harness/harness-docker-runner/engine/spec"
	"github.com/harness/harness-docker-runner/pipeline"
	"github.com/harness/ti-client/types"
	"github.com/sirupsen/logrus"
)

const (
	coverageTelemetryEnv   = "HARNESS_COVERAGE_TELEMETRY_FILE"
	maxCoverageMarkerBytes = 64 << 10
)

// setCoverageTelemetryEnv gives the step a runner-owned marker path and removes
// any marker left by an earlier attempt. Detached steps have no response in
// which coverage telemetry could be returned.
func setCoverageTelemetryEnv(step *spec.Step) string {
	if step.Detach {
		return ""
	}
	path, ok := coverageTelemetryHostPath(step.ID)
	if !ok {
		return ""
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		logrus.WithError(err).WithField("path", path).Warnln("failed to remove stale coverage telemetry marker")
	}
	if step.Envs == nil {
		step.Envs = map[string]string{}
	}
	step.Envs[coverageTelemetryEnv] = stepPath(step, path)
	return path
}

func coverageTelemetryHostPath(stepID string) (string, bool) {
	if stepID == "" || stepID != filepath.Base(stepID) {
		return "", false
	}
	shared := filepath.Clean(pipeline.GetSharedVolPath())
	path := filepath.Clean(filepath.Join(shared, stepID+"-coverage-telemetry.json"))
	if !pathIsUnder(shared, path) {
		return "", false
	}
	return path, true
}

func fillCoverageTelemetry(path string, telemetryData *types.TelemetryData) {
	if path == "" || telemetryData == nil {
		return
	}
	defer os.Remove(path) //nolint:errcheck

	f, err := openRegularNoFollow(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logrus.WithError(err).WithField("path", path).Warnln("failed to open coverage telemetry marker")
		}
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCoverageMarkerBytes+1))
	if err != nil {
		logrus.WithError(err).WithField("path", path).Warnln("failed to read coverage telemetry marker")
		return
	}
	if len(data) > maxCoverageMarkerBytes {
		logrus.WithField("path", path).WithField("max_bytes", maxCoverageMarkerBytes).
			Warnln("coverage telemetry marker is too large, ignoring it")
		return
	}

	// The JSON keys must match the marker written by the harness CLI and hcli.
	var marker types.CoverageMetaData
	if err := json.Unmarshal(data, &marker); err != nil {
		logrus.WithError(err).WithField("path", path).Warnln("failed to parse coverage telemetry marker")
		return
	}
	var targets []types.CoverageTarget
	for _, target := range marker.Targets {
		// CI Manager and the K8s addon carry counts as int32.
		if target.ReportCount >= 1 && target.ReportCount <= math.MaxInt32 {
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return
	}
	telemetryData.CoverageMetaData = types.CoverageMetaData{Uploaded: true, Targets: targets}
}

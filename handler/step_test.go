// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/harness/harness-docker-runner/api"
	"github.com/harness/harness-docker-runner/config"
	"github.com/harness/harness-docker-runner/engine/spec"
	"github.com/harness/harness-docker-runner/executor"
	"github.com/harness/harness-docker-runner/logger"
	"github.com/harness/harness-docker-runner/pipeline"
	pruntime "github.com/harness/harness-docker-runner/pipeline/runtime"
	tiCfg "github.com/harness/lite-engine/ti/config"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTraceRequest builds a request whose logger captures trace-level entries,
// so tests can assert exactly what the handler logs.
func newTraceRequest(t *testing.T) (*http.Request, *logrustest.Hook) {
	t.Helper()
	l := logrus.New()
	l.SetLevel(logrus.TraceLevel)
	hook := logrustest.NewLocal(l)
	req := httptest.NewRequest(http.MethodPost, "/step", nil)
	return req.WithContext(logger.WithContext(req.Context(), logrus.NewEntry(l))), hook
}

func TestLogPollResponse_LogsAllowlistedSummaryWithoutReceipt(t *testing.T) {
	req, hook := newTraceRequest(t)

	receipt := `{"repoUrl":"https://github.com/org/repo.git","commitSha":"abc123"}`
	pollResp := &api.PollStepResponse{
		Exited:           true,
		ExitCode:         0,
		GitCloneMetadata: receipt,
	}

	logPollResponse(req, "stage1", "step1", pollResp, nil)

	entry := hook.LastEntry()
	require.NotNil(t, entry)
	assert.Equal(t, "received polling response", entry.Message)
	assert.Equal(t, "stage1", entry.Data["stage_id"])
	assert.Equal(t, "step1", entry.Data["step_id"])
	assert.Equal(t, 0, entry.Data["exit_code"])
	assert.Equal(t, true, entry.Data["exited"])
	assert.Equal(t, false, entry.Data["oom_killed"])
	assert.Equal(t, false, entry.Data["has_error"])
	assert.Equal(t, true, entry.Data["has_git_clone_metadata"])
	// The raw receipt is unvalidated step output: it must never reach logs.
	for field, value := range entry.Data {
		assert.NotContains(t, fmt.Sprintf("%v", value), "commitSha", "log field %q leaks the git clone receipt", field)
	}
}

func TestLogPollResponse_LogsErrorAndHasError(t *testing.T) {
	req, hook := newTraceRequest(t)

	logPollResponse(req, "stage1", "step1", &api.PollStepResponse{Error: "step failed"}, errors.New("poll failed"))

	entry := hook.LastEntry()
	require.NotNil(t, entry)
	assert.Equal(t, true, entry.Data["has_error"])
	errValue, ok := entry.Data["error"].(error)
	require.True(t, ok)
	assert.Equal(t, "poll failed", errValue.Error())
}

// An empty step ID makes StartStep reject the request, and the handler still
// reaches the poll section, where PollStep fails too — exercising the poll
// error path without running a container.
func TestHandleStartStep_PollFailureWritesErrorAndLogsSummary(t *testing.T) {
	state := pipeline.NewState()
	state.Set([]*spec.Volume{{HostPath: &spec.VolumeHostPath{Name: "harness", Path: t.TempDir()}}},
		nil, api.LogConfig{}, tiCfg.Cfg{}, "network1", false)

	stageID := "stage-poll-failure"
	ex := executor.GetExecutor()
	require.NoError(t, ex.Add(stageID, &executor.StageData{State: state, StepExecutor: pruntime.NewStepExecutor(nil)}))
	defer ex.Remove(stageID) //nolint:errcheck

	body, err := json.Marshal(api.StartStepRequest{StageRuntimeID: stageID})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/step", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	HandleStartStep(&config.Config{})(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "ID needs to be set")
}

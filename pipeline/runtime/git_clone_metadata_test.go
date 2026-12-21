// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/harness-docker-runner/api"
	"github.com/harness/harness-docker-runner/engine"
	"github.com/harness/harness-docker-runner/engine/spec"
	"github.com/harness/harness-docker-runner/logstream"
	"github.com/harness/harness-docker-runner/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nopLogClient struct{}

func (nopLogClient) Upload(context.Context, string, []*logstream.Line) error { return nil }
func (nopLogClient) Open(context.Context, string) error                      { return nil }
func (nopLogClient) Close(context.Context, string) error                     { return nil }
func (nopLogClient) Write(context.Context, string, []*logstream.Line) error  { return nil }

func hostEngine(t *testing.T) *engine.Engine {
	t.Helper()
	disableDocker := false
	eng := &engine.Engine{}
	require.NoError(t, eng.Setup(context.Background(), &spec.PipelineConfig{EnableDockerSetup: &disableDocker}))
	return eng
}

func hideScript() *bool {
	v := false
	return &v
}

const sampleGitCloneReceipt = `{"repoUrl":"https://github.com/acme/app.git","commitSha":"abc123","refType":"pr","prNumber":17,"linesOfCode":48210,"branch":"main","tag":"v1.2.3","repoName":"app","orgName":"acme","timestamp":1732040000000,"scmType":"GITHUB"}`

func gitCloneReceiptPath(stepID string) string {
	return fmt.Sprintf("%s/%s-git-clone-metadata.json", pipeline.GetSharedVolPath(), stepID)
}

func writeGitCloneReceipt(t *testing.T, stepID, content string) {
	t.Helper()
	path := gitCloneReceiptPath(stepID)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	t.Cleanup(func() { _ = os.Remove(path) })
}

func TestReadGitCloneMetadata_FilePresent_ReturnsRawJSON(t *testing.T) {
	writeGitCloneReceipt(t, "gc-present", sampleGitCloneReceipt)
	assert.Equal(t, sampleGitCloneReceipt, readGitCloneMetadata("gc-present"))
}

func TestReadGitCloneMetadata_FileMissing_ReturnsEmpty(t *testing.T) {
	assert.Empty(t, readGitCloneMetadata("gc-does-not-exist"))
}

func TestReadGitCloneMetadata_EmptyFile_ReturnsEmpty(t *testing.T) {
	writeGitCloneReceipt(t, "gc-empty", "")
	assert.Empty(t, readGitCloneMetadata("gc-empty"))
}

func TestReadGitCloneMetadata_IsolatedPerStep(t *testing.T) {
	writeGitCloneReceipt(t, "gc-a", `{"commitSha":"aaa"}`)
	writeGitCloneReceipt(t, "gc-b", `{"commitSha":"bbb"}`)

	a := readGitCloneMetadata("gc-a")
	b := readGitCloneMetadata("gc-b")
	assert.Contains(t, a, "aaa")
	assert.NotContains(t, a, "bbb")
	assert.Contains(t, b, "bbb")
	assert.NotContains(t, b, "aaa")
}

func TestReadGitCloneMetadata_DoesNotParse(t *testing.T) {
	// The runner is a transport only; the manager parses. Malformed content must pass through.
	writeGitCloneReceipt(t, "gc-raw", "not json at all")
	assert.Equal(t, "not json at all", readGitCloneMetadata("gc-raw"))
}

func TestConvertStatus_CarriesGitCloneMetadata(t *testing.T) {
	resp := convertStatus(StepStatus{
		Status:           Complete,
		State:            &runtime.State{Exited: true, ExitCode: 0},
		GitCloneMetadata: sampleGitCloneReceipt,
	})
	assert.Equal(t, sampleGitCloneReceipt, resp.GitCloneMetadata)
}

func TestConvertStatus_NoMetadata_LeavesFieldEmpty(t *testing.T) {
	resp := convertStatus(StepStatus{Status: Complete, State: &runtime.State{Exited: true}})
	assert.Empty(t, resp.GitCloneMetadata)
}

func TestConvertStatus_FailedStep_StillCarriesMetadata(t *testing.T) {
	// Current behaviour: forwarded regardless of exit code; the manager only consumes it on success.
	resp := convertStatus(StepStatus{
		Status:           Complete,
		State:            &runtime.State{Exited: true, ExitCode: 1},
		StepErr:          fmt.Errorf("boom"),
		GitCloneMetadata: sampleGitCloneReceipt,
	})
	assert.Equal(t, 255, resp.ExitCode)
	assert.Equal(t, sampleGitCloneReceipt, resp.GitCloneMetadata)
}

func TestPollStepResponse_JSONKey_GitCloneMetadata(t *testing.T) {
	// The delegate's ExecuteStepResponse binds to exactly this wire key.
	with, err := json.Marshal(convertStatus(StepStatus{GitCloneMetadata: sampleGitCloneReceipt}))
	require.NoError(t, err)
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(with, &m))
	assert.Equal(t, sampleGitCloneReceipt, m["git_clone_metadata"])
	assert.NotContains(t, string(with), "explicit_git_clone_metadata")

	without, err := json.Marshal(convertStatus(StepStatus{}))
	require.NoError(t, err)
	assert.NotContains(t, string(without), "git_clone_metadata")
}

func TestExecuteRunStep_SetsGitCloneMetadataFileEnvWhenMissing(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	id := "gc-env-set"
	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Envs:                      map[string]string{},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{"printenv HARNESS_GIT_CLONE_METADATA_FILE"},
			},
		},
	}

	_, _, _, _, _, _, err := executeRunStep(context.Background(), hostEngine(t), req, io.Discard, newTestTiConfig("p", "s"), nil)
	require.NoError(t, err)
	assert.Equal(t, gitCloneReceiptPath(id), req.Envs["HARNESS_GIT_CLONE_METADATA_FILE"])
}

func TestExecuteRunStep_OverwritesPresetGitCloneMetadataFileEnv(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	id := "gc-env-overwrite"
	preset := "/custom/path/receipt.json"
	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Envs:                      map[string]string{"HARNESS_GIT_CLONE_METADATA_FILE": preset},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{"true"},
			},
		},
	}

	_, _, _, _, _, _, err := executeRunStep(context.Background(), hostEngine(t), req, io.Discard, newTestTiConfig("p", "s"), nil)
	require.NoError(t, err)
	// A preset env is untrusted: the producer must write where the host reader looks.
	assert.Equal(t, gitCloneReceiptPath(id), req.Envs["HARNESS_GIT_CLONE_METADATA_FILE"])
}

func TestStartStep_PollCarriesGitCloneMetadataWrittenToEnvPath(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	id := "gc-start-present"
	t.Cleanup(func() { _ = os.Remove(gitCloneReceiptPath(id)) })

	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Name:                      "clone",
			WorkingDir:                t.TempDir(),
			Envs:                      map[string]string{"RECEIPT": sampleGitCloneReceipt},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{`printf %s "$RECEIPT" > "$HARNESS_GIT_CLONE_METADATA_FILE"`},
			},
		},
	}

	resp := startAndPoll(t, req)
	assert.Equal(t, sampleGitCloneReceipt, resp.GitCloneMetadata)
}

func TestStartStep_PollLeavesGitCloneMetadataEmptyWhenFileMissing(t *testing.T) {
	id := "gc-start-missing"
	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Name:                      "clone",
			WorkingDir:                t.TempDir(),
			Envs:                      map[string]string{},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{"true"},
			},
		},
	}

	resp := startAndPoll(t, req)
	assert.Empty(t, resp.GitCloneMetadata)
}

func startAndPoll(t *testing.T, req *api.StartStepRequest) *api.PollStepResponse {
	t.Helper()
	exec := NewStepExecutor(hostEngine(t))
	require.NoError(t, exec.StartStep(context.Background(), req, nil, nopLogClient{}, newTestTiConfig("p", "s"), &api.LogConfig{}))

	done := make(chan struct{})
	var resp *api.PollStepResponse
	var err error
	go func() {
		resp, err = exec.PollStep(context.Background(), &api.PollStepRequest{ID: req.ID})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("PollStep timed out")
	}
	require.NoError(t, err)
	require.NotNil(t, resp)
	return resp
}

func TestReadGitCloneMetadata_ReadsEngineOwnedPathOnly(t *testing.T) {
	// A receipt at a non-engine path is invisible even when it exists.
	custom := filepath.Join(t.TempDir(), "custom-receipt.json")
	require.NoError(t, os.WriteFile(custom, []byte(sampleGitCloneReceipt), 0o600))
	assert.Empty(t, readGitCloneMetadata("gc-custom"))

	writeGitCloneReceipt(t, "gc-owned", sampleGitCloneReceipt)
	assert.Equal(t, sampleGitCloneReceipt, readGitCloneMetadata("gc-owned"))
}

func TestReadGitCloneMetadata_RejectsSymlink(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	secret := filepath.Join(t.TempDir(), "host-secret")
	require.NoError(t, os.WriteFile(secret, []byte("host-secret-bytes"), 0o600))
	link := gitCloneReceiptPath("gc-symlink")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlinks not permitted: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	assert.Empty(t, readGitCloneMetadata("gc-symlink"))
}

func TestReadGitCloneMetadata_RejectsNamedPipe(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	mkfifo, err := exec.LookPath("mkfifo")
	if err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	path := gitCloneReceiptPath("gc-fifo")
	// The shared path is fixed, so clear anything an interrupted run left behind.
	_ = os.Remove(path)
	t.Cleanup(func() { _ = os.Remove(path) })
	if out, err := exec.CommandContext(t.Context(), mkfifo, path).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo failed: %v: %s", err, out)
	}
	assert.Empty(t, readGitCloneMetadata("gc-fifo"))
	_, err = os.Lstat(path)
	assert.True(t, os.IsNotExist(err), "named pipe receipt must be removed")
}

func TestReadGitCloneMetadata_RejectsStepIDPathEscape(t *testing.T) {
	shared := pipeline.GetSharedVolPath()
	require.NoError(t, os.MkdirAll(shared, 0o755))
	escaped := filepath.Clean(filepath.Join(shared, "..", "escape-git-clone-metadata.json"))
	require.NoError(t, os.WriteFile(escaped, []byte("should-not-be-read"), 0o600))
	t.Cleanup(func() { _ = os.Remove(escaped) })
	assert.Empty(t, readGitCloneMetadata("../escape"))
}

func TestReadGitCloneMetadata_RejectsNestedStepID(t *testing.T) {
	shared := pipeline.GetSharedVolPath()
	require.NoError(t, os.MkdirAll(shared, 0o755))
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(outside, "step1"+gitCloneMetadataFileSuffix), []byte("host-secret-bytes"), 0o600))
	link := filepath.Join(shared, "sub")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks not permitted: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })

	assert.Empty(t, readGitCloneMetadata("sub/step1"))
}

func TestReadGitCloneMetadata_RejectsOversizedFile(t *testing.T) {
	huge := strings.Repeat("x", maxGitCloneMetadataBytes+1)
	writeGitCloneReceipt(t, "gc-huge", huge)
	assert.Empty(t, readGitCloneMetadata("gc-huge"))
	_, err := os.Stat(gitCloneReceiptPath("gc-huge"))
	assert.True(t, os.IsNotExist(err), "oversized receipt must be removed")
}

func TestReadGitCloneMetadata_RejectsDirectory(t *testing.T) {
	path := gitCloneReceiptPath("gc-dir")
	require.NoError(t, os.MkdirAll(path, 0o755))
	t.Cleanup(func() { _ = os.RemoveAll(path) })
	assert.Empty(t, readGitCloneMetadata("gc-dir"))
}

func TestReadGitCloneMetadata_RemovesFileAfterRead(t *testing.T) {
	writeGitCloneReceipt(t, "gc-rm", sampleGitCloneReceipt)
	assert.Equal(t, sampleGitCloneReceipt, readGitCloneMetadata("gc-rm"))
	_, err := os.Stat(gitCloneReceiptPath("gc-rm"))
	assert.True(t, os.IsNotExist(err))
}

func TestReadGitCloneMetadata_UnreadableFile(t *testing.T) {
	writeGitCloneReceipt(t, "gc-unreadable", sampleGitCloneReceipt)
	path := gitCloneReceiptPath("gc-unreadable")
	require.NoError(t, os.Chmod(path, 0))
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
	if f, err := os.Open(path); err == nil {
		_ = f.Close()
		t.Skip("process can open mode-000 files")
	}
	assert.Empty(t, readGitCloneMetadata("gc-unreadable"))
}

func TestInjectGitCloneMetadataFileEnv_SetsEnvWhenNilMap(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	step := &spec.Step{ID: "gc-nil-envs"}
	injectGitCloneMetadataFileEnv(step)
	require.NotNil(t, step.Envs)
	// No image → host step → stepPath passes the host path through.
	assert.Equal(t, gitCloneReceiptPath("gc-nil-envs"), step.Envs["HARNESS_GIT_CLONE_METADATA_FILE"])
}

func TestInjectGitCloneMetadataFileEnv_SkipsEscapingStepID(t *testing.T) {
	step := &spec.Step{ID: "../escape", Envs: map[string]string{"HARNESS_GIT_CLONE_METADATA_FILE": "preset"}}
	injectGitCloneMetadataFileEnv(step)
	assert.Equal(t, "preset", step.Envs["HARNESS_GIT_CLONE_METADATA_FILE"])
}

func TestRemoveStaleGitCloneMetadata_RemovesReceipt(t *testing.T) {
	writeGitCloneReceipt(t, "gc-stale", sampleGitCloneReceipt)
	require.NoError(t, removeStaleGitCloneMetadata("gc-stale"))
	_, err := os.Stat(gitCloneReceiptPath("gc-stale"))
	assert.True(t, os.IsNotExist(err))
}

func TestRemoveStaleGitCloneMetadata_MissingReceiptIsNil(t *testing.T) {
	assert.NoError(t, removeStaleGitCloneMetadata("gc-stale-missing"))
}

func TestRemoveStaleGitCloneMetadata_UnremovablePathReturnsError(t *testing.T) {
	// A non-empty directory at the receipt path cannot be removed by os.Remove.
	path := gitCloneReceiptPath("gc-stuck-dir")
	require.NoError(t, os.MkdirAll(path, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(path, "payload"), []byte("x"), 0o644))
	t.Cleanup(func() {
		_ = os.Remove(filepath.Join(path, "payload"))
		_ = os.Remove(path)
	})
	assert.Error(t, removeStaleGitCloneMetadata("gc-stuck-dir"))
}

func TestRemoveStaleGitCloneMetadata_RejectsInvalidStepID(t *testing.T) {
	// An empty or escaping step ID yields no receipt path, so there is nothing
	// to remove and cleanup is a no-op.
	assert.NoError(t, removeStaleGitCloneMetadata(""))
	assert.NoError(t, removeStaleGitCloneMetadata("../escape"))
}

func TestPathIsUnder_RelError(t *testing.T) {
	// Mixed abs/rel cannot produce a relative path; treat as not under the root.
	assert.False(t, pathIsUnder("/tmp/engine", "relative"))
}

func TestStartStep_EarlyReturnClearsStaleGitCloneReceipt(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	id := "gc-early-return"
	writeGitCloneReceipt(t, id, sampleGitCloneReceipt)
	// Outputs with no command fails validation, returning before the step runs.
	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Envs:                      map[string]string{},
			Outputs:                   []*api.OutputV2{{Key: "k"}},
			ShowScriptInExecutionLogs: hideScript(),
			Run:                       api.RunConfig{},
		},
	}

	resp := startAndPoll(t, req)
	assert.Empty(t, resp.GitCloneMetadata, "stale receipt must not surface after an early return")
}

func TestStartStep_OmitsGitCloneMetadataWhenStaleReceiptCannotBeRemoved(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	id := "gc-stuck"
	writeGitCloneReceipt(t, id, sampleGitCloneReceipt)

	// Inject an unlink failure: the leftover receipt stays readable, but the
	// pre-run cleanup cannot remove it. Deterministic on every platform.
	origRemove := osRemove
	osRemove = func(string) error { return fmt.Errorf("injected unlink failure") }
	t.Cleanup(func() { osRemove = origRemove })

	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Name:                      "clone",
			WorkingDir:                t.TempDir(),
			Envs:                      map[string]string{},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{"true"},
			},
		},
	}

	resp := startAndPoll(t, req)
	// The step itself succeeds; only the untrustworthy receipt is dropped.
	assert.True(t, resp.Exited)
	assert.Equal(t, 0, resp.ExitCode)
	assert.Empty(t, resp.Error)
	assert.Empty(t, resp.GitCloneMetadata, "an unremovable stale receipt must not be attributed to this step")
}

func TestStartStep_SecondPollKeepsGitCloneMetadataAfterFileRemoved(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	id := "gc-poll-twice"
	t.Cleanup(func() { _ = os.Remove(gitCloneReceiptPath(id)) })

	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Name:                      "clone",
			WorkingDir:                t.TempDir(),
			Envs:                      map[string]string{"RECEIPT": sampleGitCloneReceipt},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{`printf %s "$RECEIPT" > "$HARNESS_GIT_CLONE_METADATA_FILE"`},
			},
		},
	}

	exec := NewStepExecutor(hostEngine(t))
	require.NoError(t, exec.StartStep(context.Background(), req, nil, nopLogClient{}, newTestTiConfig("p", "s"), &api.LogConfig{}))

	var first *api.PollStepResponse
	done := make(chan struct{})
	go func() {
		var err error
		first, err = exec.PollStep(context.Background(), &api.PollStepRequest{ID: id})
		assert.NoError(t, err)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("PollStep timed out")
	}
	assert.Equal(t, sampleGitCloneReceipt, first.GitCloneMetadata)
	_, statErr := os.Stat(gitCloneReceiptPath(id))
	assert.True(t, os.IsNotExist(statErr), "receipt must be removed after collection")

	// The file is gone; the retained step status must still serve the metadata.
	second, err := exec.PollStep(context.Background(), &api.PollStepRequest{ID: id})
	require.NoError(t, err)
	assert.Equal(t, sampleGitCloneReceipt, second.GitCloneMetadata)
}

func TestStartStep_FreshExecutorReusedStepIDDoesNotReturnStaleReceipt(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	id := "gc-reuse-id"
	writeGitCloneReceipt(t, id, sampleGitCloneReceipt)

	noWrite := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:                        id,
			Kind:                      api.Run,
			Name:                      "clone",
			WorkingDir:                t.TempDir(),
			Envs:                      map[string]string{},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{"true"},
			},
		},
	}

	first := startAndPoll(t, noWrite)
	assert.Empty(t, first.GitCloneMetadata, "stale disk receipt must not be returned")

	writeGitCloneReceipt(t, id, `{"commitSha":"stale-again"}`)
	second := startAndPoll(t, noWrite)
	assert.Empty(t, second.GitCloneMetadata, "fresh executor must not pick up a leftover receipt")
}

func TestStartStep_PollIgnoresPresetEnvPathAndReadsEngineOwnedFile(t *testing.T) {
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	id := "gc-start-custom"
	t.Cleanup(func() { _ = os.Remove(gitCloneReceiptPath(id)) })
	custom := filepath.Join(t.TempDir(), "receipt.json")
	require.NoError(t, os.WriteFile(custom, []byte(`{"commitSha":"from-preset-env"}`), 0o600))

	req := &api.StartStepRequest{
		StartStepRequestConfig: api.StartStepRequestConfig{
			ID:         id,
			Kind:       api.Run,
			Name:       "clone",
			WorkingDir: t.TempDir(),
			Envs: map[string]string{
				"RECEIPT":                         sampleGitCloneReceipt,
				"HARNESS_GIT_CLONE_METADATA_FILE": custom,
			},
			ShowScriptInExecutionLogs: hideScript(),
			Run: api.RunConfig{
				Entrypoint: []string{"/bin/sh", "-c"},
				Command:    []string{`printf %s "$RECEIPT" > "$HARNESS_GIT_CLONE_METADATA_FILE"`},
			},
		},
	}

	resp := startAndPoll(t, req)
	// The preset path is overwritten with the engine-owned one, so the write
	// lands where the reader looks and the decoy at the custom path is ignored.
	assert.Equal(t, sampleGitCloneReceipt, resp.GitCloneMetadata)
}

package runtime

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/harness/harness-docker-runner/api"
	leapi "github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/ti/callgraph"
	tiCfg "github.com/harness/lite-engine/ti/config"
	"github.com/harness/ti-client/types"
)

func TestCollectTestReportsAndCallgraphPassesParsedTests(t *testing.T) {
	origParse, origUpload := parseAndUploadTestsFn, uploadCallgraphFn
	defer func() { parseAndUploadTestsFn, uploadCallgraphFn = origParse, origUpload }()

	want := []*types.TestCase{{Name: "A", ClassName: "pkg.C", FileName: "C.cs"}, {Name: "B"}}
	parseAndUploadTestsFn = func(_ context.Context, _ leapi.TestReport, _ string, _ string, _ *logrus.Logger, _ *tiCfg.Cfg, _ *types.TestIntelligenceMetaData, _ map[string]string) ([]*types.TestCase, error) {
		return want, nil
	}
	var got []*types.TestCase
	var gotDir string
	uploadCallgraphFn = func(_ context.Context, _ string, _ int64, _ *logrus.Logger, _ time.Time, _ *tiCfg.Cfg, dir string, _ string, tests []*types.TestCase, _ bool, _ *leapi.StartStepRequest) (*callgraph.Callgraph, error) {
		got, gotDir = tests, dir
		return nil, nil
	}

	r := &api.StartStepRequest{}
	r.Envs = map[string]string{"HARNESS_CI_TEST_SUMMARY_OUTPUT_FF": "true"}
	ret := collectTestReportsAndCallgraph(context.Background(), logrus.New(), r, "step", time.Now(), nil, &types.TelemetryData{}, "%s/cg")

	require.Equal(t, want, got)
	require.Equal(t, "2", ret["total_tests"])
	require.Equal(t, "%s/cg", gotDir)
}

// A failed upload must not drop the parsed tests: they feed the summary outputs.
func TestCollectTestReportsAndCallgraphKeepsTestsOnUploadError(t *testing.T) {
	origParse, origUpload := parseAndUploadTestsFn, uploadCallgraphFn
	defer func() { parseAndUploadTestsFn, uploadCallgraphFn = origParse, origUpload }()

	want := []*types.TestCase{{Name: "A"}}
	parseAndUploadTestsFn = func(context.Context, leapi.TestReport, string, string, *logrus.Logger, *tiCfg.Cfg, *types.TestIntelligenceMetaData, map[string]string) ([]*types.TestCase, error) {
		return want, errors.New("upload failed")
	}
	uploadCallgraphFn = func(context.Context, string, int64, *logrus.Logger, time.Time, *tiCfg.Cfg, string, string, []*types.TestCase, bool, *leapi.StartStepRequest) (*callgraph.Callgraph, error) {
		return nil, nil
	}

	r := &api.StartStepRequest{}
	r.Envs = map[string]string{"HARNESS_CI_TEST_SUMMARY_OUTPUT_FF": "true"}
	ret := collectTestReportsAndCallgraph(context.Background(), logrus.New(), r, "step", time.Now(), nil, &types.TelemetryData{}, "x")
	require.Equal(t, "1", ret["total_tests"])
}

const junitTwoCases = `<testsuite name="s"><testcase classname="pkg.C" name="a" time="0.1"/><testcase classname="pkg.C" name="b" time="0.2"><failure message="x"/></testcase></testsuite>`

func newTestTiCfg(t *testing.T, endpoint string) *tiCfg.Cfg {
	t.Helper()
	c := tiCfg.New(endpoint, "tok", "acc", "org", "proj", "pipe", "1", "stage", "repo", "sha", "", "", "", "", t.TempDir(), "", false, "", "")
	return &c
}

func writeJunit(t *testing.T) (string, leapi.TestReport) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "r.xml"), []byte(junitTwoCases), 0o600))
	rep := leapi.TestReport{Kind: leapi.Junit}
	rep.Junit.Paths = []string{"r.xml"}
	return dir, rep
}

func TestParseAndUploadTestsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	dir, rep := writeJunit(t)
	meta := &types.TestIntelligenceMetaData{}

	tests, err := parseAndUploadTests(context.Background(), rep, dir, "step", logrus.New(), newTestTiCfg(t, srv.URL), meta, nil)

	require.NoError(t, err)
	require.Len(t, tests, 2)
	require.Equal(t, 2, meta.TotalTests)
	require.Equal(t, 1, meta.TotalTestClasses)
}

// Upload failure (empty step id is rejected by the client) must still return the parsed tests.
func TestParseAndUploadTestsKeepsTestsOnUploadError(t *testing.T) {
	dir, rep := writeJunit(t)
	meta := &types.TestIntelligenceMetaData{}

	tests, err := parseAndUploadTests(context.Background(), rep, dir, "", logrus.New(), newTestTiCfg(t, "http://127.0.0.1:1"), meta, nil)

	require.Error(t, err)
	require.Len(t, tests, 2)
	require.Equal(t, 2, meta.TotalTests)
}

func TestParseAndUploadTestsNoTestsOrParseError(t *testing.T) {
	meta := &types.TestIntelligenceMetaData{}

	tests, err := parseAndUploadTests(context.Background(), leapi.TestReport{Kind: leapi.Junit}, t.TempDir(), "step", logrus.New(), nil, meta, nil)
	require.NoError(t, err)
	require.Nil(t, tests)
	require.Zero(t, meta.TotalTests)

	tests, err = parseAndUploadTests(context.Background(), leapi.TestReport{Kind: leapi.ReportType(99)}, t.TempDir(), "step", logrus.New(), nil, meta, nil)
	require.Error(t, err)
	require.Nil(t, tests)
}

func TestCollectTestReportsAndCallgraphLogsCallgraphError(t *testing.T) {
	origParse, origUpload := parseAndUploadTestsFn, uploadCallgraphFn
	defer func() { parseAndUploadTestsFn, uploadCallgraphFn = origParse, origUpload }()

	parseAndUploadTestsFn = func(context.Context, leapi.TestReport, string, string, *logrus.Logger, *tiCfg.Cfg, *types.TestIntelligenceMetaData, map[string]string) ([]*types.TestCase, error) {
		return []*types.TestCase{{Name: "A"}}, nil
	}
	uploadCallgraphFn = func(context.Context, string, int64, *logrus.Logger, time.Time, *tiCfg.Cfg, string, string, []*types.TestCase, bool, *leapi.StartStepRequest) (*callgraph.Callgraph, error) {
		return nil, errors.New("cg failed")
	}

	var buf bytes.Buffer
	log := logrus.New()
	log.Out = &buf
	r := &api.StartStepRequest{}
	r.Envs = map[string]string{"HARNESS_CI_TEST_SUMMARY_OUTPUT_FF": "true"}
	ret := collectTestReportsAndCallgraph(context.Background(), log, r, "step", time.Now(), nil, &types.TelemetryData{}, "x")

	require.Contains(t, buf.String(), "unable to collect callgraph")
	require.Contains(t, buf.String(), "cg failed")
	require.Equal(t, "1", ret["total_tests"])
}

func TestMergeSummaryOutputs(t *testing.T) {
	summary := map[string]string{"total_tests": "3"}

	// nil outputs (output read failed) must not panic
	require.Equal(t, summary, mergeSummaryOutputs(nil, summary))
	// existing outputs are kept
	require.Equal(t, map[string]string{"a": "1", "total_tests": "3"}, mergeSummaryOutputs(map[string]string{"a": "1"}, summary))
	// empty summary leaves outputs (even nil) untouched
	require.Nil(t, mergeSummaryOutputs(nil, nil))
}

func TestParseUploadAndSummarize(t *testing.T) {
	origParse := parseAndUploadTestsFn
	defer func() { parseAndUploadTestsFn = origParse }()
	tests := []*types.TestCase{{Name: "a"}}
	var uploadErr error
	parseAndUploadTestsFn = func(context.Context, leapi.TestReport, string, string, *logrus.Logger, *tiCfg.Cfg, *types.TestIntelligenceMetaData, map[string]string) ([]*types.TestCase, error) {
		return tests, uploadErr
	}
	r := &api.StartStepRequest{}
	r.Envs = map[string]string{"HARNESS_CI_TEST_SUMMARY_OUTPUT_FF": "true"}
	call := func() map[string]string {
		return parseUploadAndSummarize(context.Background(), logrus.New(), r, "step", nil, &types.TelemetryData{})
	}

	// no junit paths: summary skipped
	require.Empty(t, call())

	// junit paths + upload error: summary still computed from the parsed tests
	r.TestReport.Junit.Paths = []string{"r.xml"}
	uploadErr = errors.New("upload failed")
	require.Equal(t, "1", call()["total_tests"])
}

func TestSaveReportSummary(t *testing.T) {
	envs := map[string]string{"HARNESS_CI_TEST_SUMMARY_OUTPUT_FF": "true"}
	tests := []*types.TestCase{{Name: "a", Result: types.Result{Status: types.StatusPassed}}, {Name: "b", Result: types.Result{Status: types.StatusFailed}}}

	out := saveReportSummary(logrus.New(), tests, envs)
	require.Equal(t, "2", out["total_tests"])
	require.Equal(t, "1", out["failed_tests"])

	// no tests: error is only logged, outputs stay empty
	require.Empty(t, saveReportSummary(logrus.New(), nil, envs))
}

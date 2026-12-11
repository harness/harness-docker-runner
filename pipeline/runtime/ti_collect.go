// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/harness/harness-docker-runner/api"
	leapi "github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/ti/callgraph"
	tiCfg "github.com/harness/lite-engine/ti/config"
	"github.com/harness/lite-engine/ti/report"
	telemetryutils "github.com/harness/ti-client/clientUtils/telemetryUtils"
	"github.com/harness/ti-client/types"
)

// Indirections so the report/callgraph collection can be unit tested.
var (
	parseAndUploadTestsFn = parseAndUploadTests
	uploadCallgraphFn     = callgraph.Upload
)

// parseAndUploadTests is report.ParseAndUploadTests, except the parsed tests are returned even when
// the upload fails. lite-engine drops them on upload error, which would lose the summary outputs
// (and callgraph test state) for a report that parsed fine.
func parseAndUploadTests(
	ctx context.Context,
	rep leapi.TestReport,
	workDir, stepID string,
	log *logrus.Logger,
	tiConfig *tiCfg.Cfg,
	meta *types.TestIntelligenceMetaData,
	envs map[string]string,
) ([]*types.TestCase, error) {
	tests, err := report.ParseTests(rep, workDir, log, envs)
	if err != nil || len(tests) == 0 {
		return nil, err
	}
	meta.TotalTests = len(tests)
	meta.TotalTestClasses = telemetryutils.CountDistinctClasses(tests)
	return tests, report.UploadTests(ctx, tests, stepID, rep.Kind, tiConfig)
}

// collectTestReportsAndCallgraph parses and uploads the test reports and then uploads the
// callgraph. The parsed tests MUST be passed to the callgraph upload: it uses them to compute
// totalTests, pathToTestNumMap and the per-chain test state. Passing nil makes every chain
// look successful and every test file look like it has exactly one test.
func collectTestReportsAndCallgraph(
	ctx context.Context,
	log *logrus.Logger,
	r *api.StartStepRequest,
	stepName string,
	start time.Time,
	tiConfig *tiCfg.Cfg,
	telemetry *types.TelemetryData,
	cgDirFormat string,
) map[string]string {
	tests, rerr := parseAndUploadTestsFn(ctx, r.TestReport, r.WorkingDir, stepName, log, tiConfig, &telemetry.TestIntelligenceMetaData, r.Envs)
	if rerr != nil {
		log.WithError(rerr).Errorln("failed to upload report")
	}

	// Passing default false for failed test rerun for now.
	leStepRequest := toLiteEngineStartStepRequest(r)
	if _, uerr := uploadCallgraphFn(ctx, stepName, time.Since(start).Milliseconds(), log, time.Now(), tiConfig, cgDirFormat, r.ID, tests, false, leStepRequest); uerr != nil {
		log.WithError(uerr).Errorln("unable to collect callgraph")
	}
	return saveReportSummary(log, tests, r.Envs)
}

// saveReportSummary returns the test summary outputs computed from the parsed tests.
// Failures (e.g. no tests parsed) are logged only: they never affect the step result.
func saveReportSummary(log *logrus.Logger, tests []*types.TestCase, envs map[string]string) map[string]string {
	outputs := make(map[string]string)
	if err := report.SaveReportSummaryToOutputs(tests, outputs, envs); err != nil {
		log.Warnf("Error while saving report summary to outputs %s", err.Error())
	} else if report.TestSummaryAsOutputEnabled(envs) {
		log.Info("Test summary set as output variables")
	}
	return outputs
}

// parseUploadAndSummarize is the run step flavour: it parses and uploads the report, then computes
// the summary outputs when junit paths are configured.
func parseUploadAndSummarize(
	ctx context.Context,
	log *logrus.Logger,
	r *api.StartStepRequest,
	stepName string,
	tiConfig *tiCfg.Cfg,
	telemetry *types.TelemetryData,
) map[string]string {
	tests, err := parseAndUploadTestsFn(ctx, r.TestReport, r.WorkingDir, stepName, log, tiConfig, &telemetry.TestIntelligenceMetaData, r.Envs)
	if err != nil {
		log.WithError(err).WithField("step", stepName).Errorln("failed to upload report")
	}
	if len(r.TestReport.Junit.Paths) == 0 {
		return map[string]string{}
	}
	return saveReportSummary(log, tests, r.Envs)
}

// mergeSummaryOutputs adds the summary to outputs. outputs is nil when reading the step outputs
// failed, so it is created here instead of panicking on the write; that read error is still
// returned by the caller.
func mergeSummaryOutputs(outputs, summary map[string]string) map[string]string {
	if len(summary) == 0 {
		return outputs
	}
	if outputs == nil {
		outputs = make(map[string]string, len(summary))
	}
	for k, v := range summary {
		outputs[k] = v
	}
	return outputs
}

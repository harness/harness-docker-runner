// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package handler

import (
	"net/http"
	"runtime"

	"github.com/harness/harness-docker-runner/api"
	"github.com/harness/harness-docker-runner/engine"
	"github.com/harness/harness-docker-runner/setup"
	"github.com/harness/harness-docker-runner/version"
	"github.com/sirupsen/logrus"
)

func HandleHealth() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		logrus.Infoln("handler: HandleHealth()")
		instanceInfo := setup.GetInstanceInfo()
		dockerOK := setup.DockerInstalled(instanceInfo)
		gitOK := setup.GitInstalled(instanceInfo)
		version := version.Version
		response := api.HealthResponse{
			Version:         version,
			DockerInstalled: dockerOK,
			GitInstalled:    gitOK,
			LiteEngineLog:   setup.GetLiteEngineLog(instanceInfo),
			OK:              dockerOK && gitOK,
			Capabilities:    capabilities(runtime.GOOS),
		}
		WriteJSON(w, response, http.StatusOK)
	}
}

// capabilities lists the optional features a runner on goos supports.
func capabilities(goos string) []string {
	var caps []string
	if engine.SharedStateBundleDeliverable(goos) {
		caps = append(caps, engine.SharedStateBundleCapability)
	}
	return caps
}

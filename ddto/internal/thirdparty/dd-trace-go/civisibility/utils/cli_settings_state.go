// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package utils

// CLISettingsFile holds the CLISettings that ddto's worker writes when ddto
// asks it for the settings before go test builds.
const CLISettingsFile = "settings.json"

// CLISettings is what the settings of the test processes in the state's test
// description enable, as the worker requested them for those processes: one
// request per service that they report. ddto builds line coverage probes only
// when CodeCoverage is true.
type CLISettings struct {
	Requests int `json:"requests"`
	// Answers counts the requests that the backend answered.
	Answers int `json:"answers"`
	// CodeCoverage is true when one of the answers enables code coverage.
	CodeCoverage bool `json:"code_coverage"`
	// Error is the first request's error when no request was answered.
	Error string `json:"error,omitempty"`
}

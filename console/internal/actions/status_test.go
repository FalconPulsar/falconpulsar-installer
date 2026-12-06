// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fullStack is a status with every service of a full install up.
func fullStack() Status {
	return Status{
		Core: true, UI: true, Gateway: true, APIHealthy: true,
		Engine: true, EngineEnabled: true,
		Copilot: true, CopilotEnabled: true,
		MCP: true, MCPEnabled: true,
		Database: true, DatabaseEnabled: true,
		Health: map[string]string{},
	}
}

func serviceNames(s Status) []string {
	var out []string
	for _, r := range s.Services() {
		out = append(out, r.Name)
	}
	return out
}

// The status used to list five containers of a seven-container stack: the
// database and the outside assistant service were in the update check and
// nowhere else.
func TestServicesListsEveryServiceOfTheInstall(t *testing.T) {
	t.Setenv("FP_HOME", t.TempDir())
	got := serviceNames(fullStack())
	want := []string{"Core", "Web UI", "AI Capabilities", "REST API",
		"AI Engine", "Command Center", "Outside assistant service", "Database"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("services = %v, want %v", got, want)
	}

	s := fullStack()
	s.EngineEnabled, s.CopilotEnabled, s.MCPEnabled = false, false, false
	got = serviceNames(s)
	want = []string{"Core", "Web UI", "AI Capabilities", "REST API", "Database"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("services with the optional ones off = %v, want %v", got, want)
	}
}

func TestAggregate(t *testing.T) {
	t.Setenv("FP_HOME", t.TempDir())
	cases := []struct {
		name string
		edit func(*Status)
		want string
	}{
		{"everything up", func(s *Status) {}, "running"},
		{"database stopped", func(s *Status) { s.Database = false }, "partial"},
		{"outside assistant service stopped", func(s *Status) { s.MCP = false }, "partial"},
		{"outside assistant service off and not running", func(s *Status) { s.MCPEnabled, s.MCP = false, false }, "running"},
		{"gateway stopped", func(s *Status) { s.Gateway = false }, "partial"},
		{"REST API not answering", func(s *Status) { s.APIHealthy = false }, "partial"},
		{"database up but unhealthy", func(s *Status) { s.Health["database"] = StateUnhealthy }, "partial"},
		{"core up but unhealthy", func(s *Status) { s.Health["core"] = StateUnhealthy }, "partial"},
		{"engine still starting", func(s *Status) { s.Health["engine"] = StateStarting }, "running"},
		{"nothing up", func(s *Status) { *s = Status{EngineEnabled: true, DatabaseEnabled: true} }, "stopped"},
		{"only the database up", func(s *Status) { *s = Status{DatabaseEnabled: true, Database: true} }, "partial"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := fullStack()
			tc.edit(&s)
			if got := s.Aggregate(); got != tc.want {
				t.Errorf("Aggregate() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestServiceStatesAndUnhealthy(t *testing.T) {
	t.Setenv("FP_HOME", t.TempDir())
	s := fullStack()
	s.Health["database"] = StateUnhealthy
	s.Health["engine"] = StateStarting
	s.Health["mcp"] = StateUnhealthy
	s.MCP = false // a stopped container has no health to report
	states := map[string]string{}
	for _, r := range s.Services() {
		states[r.Key] = r.State
	}
	want := map[string]string{
		"core": StateRunning, "ui": StateRunning, "gateway": StateRunning, "api": StateRunning,
		"engine": StateStarting, "copilot": StateRunning, "mcp": StateStopped, "database": StateUnhealthy,
	}
	if !reflect.DeepEqual(states, want) {
		t.Errorf("states = %v, want %v", states, want)
	}
	if got := s.Unhealthy(); !reflect.DeepEqual(got, []string{"database"}) {
		t.Errorf("Unhealthy() = %v, want [database]", got)
	}
}

func TestParseContainerState(t *testing.T) {
	cases := []struct {
		in     string
		up     bool
		health string
	}{
		{"running|healthy\n", true, "healthy"},
		{"running|unhealthy\n", true, "unhealthy"},
		{"running|starting\n", true, "starting"},
		{"running|\n", true, ""}, // no health check
		{"exited|unhealthy\n", false, ""},
		{"restarting|\n", false, ""},
		{"created|\n", false, ""},
		{"", false, ""},
	}
	for _, tc := range cases {
		up, health := parseContainerState(tc.in)
		if up != tc.up || health != tc.health {
			t.Errorf("parseContainerState(%q) = %v, %q; want %v, %q", tc.in, up, health, tc.up, tc.health)
		}
	}
}

// Poll asks about every container the install's .env turns on, the database
// and the outside assistant service included, and keeps what Docker said
// about their health.
func TestPollProbesTheWholeStack(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FP_HOME", home)
	env := "FP_AI_ENGINE_ENABLED=true\nFP_COPILOT_ENABLED=true\nCOMPOSE_PROFILES=engine,copilot,mcp\nFP_REST_PORT=1\n"
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	var asked []string
	prev := containerState
	containerState = func(_ context.Context, name string) (bool, string) {
		asked = append(asked, name)
		switch name {
		case "falconpulsar-postgres":
			return true, "unhealthy"
		case "falconpulsar-mcp":
			return false, ""
		case "falconpulsar-ai-engine":
			return true, "starting"
		}
		return true, "healthy"
	}
	t.Cleanup(func() { containerState = prev })

	st := Poll(context.Background())
	want := "falconpulsar-core falconpulsar-ui falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot falconpulsar-mcp falconpulsar-postgres"
	if got := strings.Join(asked, " "); got != want {
		t.Errorf("containers asked about:\n got %s\nwant %s", got, want)
	}
	if !st.Database || !st.DatabaseEnabled || st.MCP || !st.MCPEnabled {
		t.Errorf("database/mcp fields: %+v", st)
	}
	if !reflect.DeepEqual(st.Health, map[string]string{"database": StateUnhealthy, "engine": StateStarting}) {
		t.Errorf("Health = %v", st.Health)
	}
	if got := st.Aggregate(); got != "partial" {
		t.Errorf("Aggregate() = %q, want partial", got)
	}
}

func TestClassifyRegistryErrorNamesARateLimit(t *testing.T) {
	cases := map[string]string{
		"ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/core/manifests/latest: 429 Too Many Requests":   "rate_limited",
		"ERROR: toomanyrequests: You have reached your unauthenticated pull rate limit.":                                                            "rate_limited",
		"ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/core/manifests/latest: 401 Unauthorized":        "auth",
		"ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/core/manifests/latest: 403 Forbidden":           "other",
		"ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/core/manifests/latest: 503 Service Unavailable": "other",
		"ERROR: docker.io/falconpulsar/nope:latest: not found":                                                                                      "not_found",
		"ERROR: failed to do request: Head \"https://registry-1.docker.io/v2/\": dial tcp: lookup registry-1.docker.io: no such host":               "unreachable",
		"ERROR: tls: failed to verify certificate: x509: certificate signed by unknown authority":                                                   "tls",
	}
	for raw, want := range cases {
		if got := classifyRegistryError(raw); got != want {
			t.Errorf("classifyRegistryError(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestRegistryErrorReason(t *testing.T) {
	cases := map[string]string{
		"ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/core/manifests/latest: 429 Too Many Requests": "429 Too Many Requests",
		"ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/ui/manifests/latest: 403 Forbidden\nmore":     "403 Forbidden",
		"ERROR: docker.io/falconpulsar/nope:latest: not found":                                                                                    "docker.io/falconpulsar/nope:latest: not found",
		"": "",
	}
	for raw, want := range cases {
		if got := RegistryErrorReason(raw); got != want {
			t.Errorf("RegistryErrorReason(%q) = %q, want %q", raw, got, want)
		}
	}
}

// The window is narrower than Docker's line and used to cut it: nothing
// wrapped may be wider than the width asked for, and no character may be
// lost.
func TestWrapTextLosesNothing(t *testing.T) {
	raw := "ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/ai-gateway/manifests/latest: 429 Too Many Requests"
	for _, width := range []int{20, 40, 66, 200} {
		lines := WrapText(raw, width)
		for _, l := range lines {
			if len([]rune(l)) > width {
				t.Errorf("width %d: line %q is %d wide", width, l, len([]rune(l)))
			}
		}
		if got, want := strings.ReplaceAll(strings.Join(lines, ""), " ", ""), strings.ReplaceAll(raw, " ", ""); got != want {
			t.Errorf("width %d: text changed:\n got %s\nwant %s", width, got, want)
		}
	}
	if got := WrapText("one\ntwo three", 40); !reflect.DeepEqual(got, []string{"one", "two three"}) {
		t.Errorf("line breaks: %v", got)
	}
}

func TestUpdateCheckResultErrors(t *testing.T) {
	res := UpdateCheckResult{Components: []ComponentUpdateStatus{
		{Name: "Core"},
		{Name: "Web UI", ErrorKind: "rate_limited", Error: "first"},
		{Name: "Database", ErrorKind: "other", Error: "second"},
		{Name: "AI Engine", ErrorKind: "rate_limited", Error: "third"},
	}}
	if kind, raw := res.FirstError(); kind != "rate_limited" || raw != "first" {
		t.Errorf("FirstError() = %q, %q", kind, raw)
	}
	if got := res.ErrorKinds(); !reflect.DeepEqual(got, []string{"rate_limited", "other"}) {
		t.Errorf("ErrorKinds() = %v", got)
	}
	for _, kind := range []string{"rate_limited", "auth", "unreachable", "tls", "not_found", "other"} {
		if RegistryAdvice(kind) == "" {
			t.Errorf("no advice for %q", kind)
		}
	}
	if !strings.Contains(RegistryAdvice("rate_limited"), "docker login") {
		t.Error("the rate-limit advice does not name docker login")
	}
}

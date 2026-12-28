// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package tui

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/actions"
)

// tagRe matches tview's colour and style tags, which take no room on screen.
var tagRe = regexp.MustCompile(`\[[#a-zA-Z0-9:,-]*\]`)

func visible(s string) string { return tagRe.ReplaceAllString(s, "") }

// The Details panel listed five of a full install's seven containers.
func TestDetailsTextListsEveryService(t *testing.T) {
	t.Setenv("FP_HOME", t.TempDir())
	st := actions.Status{
		Core: true, UI: true, Gateway: true, APIHealthy: true,
		Engine: true, EngineEnabled: true, Copilot: true, CopilotEnabled: true,
		MCP: true, MCPEnabled: true, Database: true, DatabaseEnabled: true,
		Health: map[string]string{"database": actions.StateUnhealthy},
	}
	text := visible(detailsText(st, 7, "1.2.3", "/home/fp"))
	for _, want := range []string{
		"Database\n", // the selected row's name heads the panel
		"Stack aggregate: partial",
		"Core                      running",
		"Outside assistant service running",
		"Database                  unhealthy",
		"Command Center            running",
		"Version 1.2.3 — /home/fp",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("details panel lacks %q:\n%s", want, text)
		}
	}
	// A selection past the end falls back to the first row rather than panic.
	if got := visible(detailsText(st, 99, "v", "h")); !strings.HasPrefix(got, "Core\n") {
		t.Errorf("out-of-range selection: %q", got[:20])
	}
}

// Docker's error line is longer than the update panel is wide, and the panel
// cut it before the status that says why. Every line must fit, and the
// status and the remedy must be on screen.
func TestUpdateCheckTextShowsTheWholeRegistryError(t *testing.T) {
	t.Setenv("FP_HOME", t.TempDir())
	// The remedy depends on whether this account is signed in to Docker Hub,
	// so the test says so itself: a CI machine may come signed in.
	docker := t.TempDir()
	t.Setenv("DOCKER_CONFIG", docker)
	res := actions.UpdateCheckResult{Registry: "falconpulsar", Tag: "latest", AnyError: true}
	for _, n := range []string{"core", "ui", "ai-gateway", "ai-engine", "copilot", "mcp", "postgres"} {
		res.Components = append(res.Components, actions.ComponentUpdateStatus{
			Name:      n,
			ErrorKind: "rate_limited",
			Error:     "ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/" + n + "/manifests/latest: 429 Too Many Requests",
		})
	}
	text := visible(updateCheckText(res))
	for i, line := range strings.Split(text, "\n") {
		if w := len([]rune(line)); w > updateModalText {
			t.Errorf("line %d is %d wide, the panel shows %d: %q", i+1, w, updateModalText, line)
		}
	}
	for _, want := range []string{"registry error (rate_limited)", "429 Too Many Requests", "First error:", "docker login"} {
		if !strings.Contains(text, want) {
			t.Errorf("update panel lacks %q:\n%s", want, text)
		}
	}

	// Signed in, another sign-in is no remedy.
	if err := os.WriteFile(filepath.Join(docker, "config.json"),
		[]byte(`{"auths":{"https://index.docker.io/v1/":{"auth":"dGVzdDp0ZXN0"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	signedIn := visible(updateCheckText(res))
	if !strings.Contains(signedIn, "is signed in to Docker Hub") || strings.Contains(signedIn, "docker login") {
		t.Errorf("update panel for a signed-in account:\n%s", signedIn)
	}

	// The same for a healthy check that found a newer fp: the installed
	// version used to fall past the panel's edge.
	ok := actions.UpdateCheckResult{Registry: "falconpulsar", Tag: "latest", HostAny: true,
		InstallerReleaseURL: "https://github.com/FalconPulsar/falconpulsar-installer/releases",
		Components: []actions.ComponentUpdateStatus{
			{Name: "Outside assistant service", LocalDigest: "sha256:a", RemoteDigest: "sha256:a"},
		},
		HostComponents: []actions.HostComponentStatus{
			{Name: "fp CLI", UpdateAvailable: true, InstalledVersion: "0.1.4-alpha.118", LatestVersion: "0.1.4-alpha.119"},
		},
	}
	okText := visible(updateCheckText(ok))
	for i, line := range strings.Split(okText, "\n") {
		if w := len([]rune(line)); w > updateModalText {
			t.Errorf("line %d is %d wide, the panel shows %d: %q", i+1, w, updateModalText, line)
		}
	}
	for _, want := range []string{"v0.1.4-alpha.119 available", "installed: v0.1.4-alpha.118"} {
		if !strings.Contains(okText, want) {
			t.Errorf("update panel lacks %q:\n%s", want, okText)
		}
	}
	// An update only the installer can bring is not offered for applying.
	ok.InstallerTooOld = true
	ok.Components = append(ok.Components, actions.ComponentUpdateStatus{Name: "AI Engine", LocalDigest: "a", NeedsInstaller: []string{"postgres"}})
	if tooOld := visible(updateCheckText(ok)); !strings.Contains(tooOld, "needs the installer (postgres)") ||
		!strings.Contains(tooOld, "the installer adds it") || strings.Contains(tooOld, "apply now") {
		t.Errorf("update panel does not send the operator to the installer:\n%s", tooOld)
	}
	if n := strings.Count(text, "\n"); n+1 > 34 {
		t.Errorf("update panel is %d lines, the window shows 34", n+1)
	}
}

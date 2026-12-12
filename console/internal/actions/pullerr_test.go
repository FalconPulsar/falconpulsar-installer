// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What Docker wrote when Docker Hub limited this address (made-up host names
// aside, the shape of a real refusal).
const pull429 = ` ✘ Image falconpulsar/core:latest  Error unknown: failed to resolve reference "docker.io/falconpulsar/core:latest": unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/core/manifests/latest: 429 Too Many Requests
 ! Image falconpulsar/ui:latest  Interrupted
Error response from daemon: unknown: failed to resolve reference "docker.io/falconpulsar/core:latest": unexpected status from HEAD request to https://registry-1.docker.io/v2/falconpulsar/core/manifests/latest: 429 Too Many Requests
`

func stubPullWho(t *testing.T, who string, signedIn bool) {
	t.Helper()
	keepUser, keepSigned := pullUser, pullSignedIn
	t.Cleanup(func() { pullUser, pullSignedIn = keepUser, keepSigned })
	pullUser = func() string { return who }
	pullSignedIn = func(string) bool { return signedIn }
}

func TestPullLimitedAndNotSignedInSaysWhoToSignIn(t *testing.T) {
	stubPullWho(t, "falconpulsar", false)
	t.Setenv("SUDO_USER", "operator")
	var out strings.Builder
	err := explainPullFailure(&out, pull429, errors.New("exit status 1"))
	if err == nil || err.Error() != "the images could not be downloaded: 429 Too Many Requests" {
		t.Fatalf("err = %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"Docker Hub refused the download: 429 Too Many Requests.",
		"every machine behind that address counts",
		"falconpulsar is not signed in to Docker Hub",
		"    sudo -u falconpulsar -H docker login\n",
		"wait about an hour",
		"The download changed nothing",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "registry-1.docker.io/v2") {
		t.Errorf("the explanation repeats Docker's raw line:\n%s", got)
	}
}

func TestPullLimitedWhileSignedInSaysTheAccountIsUsedUp(t *testing.T) {
	stubPullWho(t, "falconpulsar", true)
	var out strings.Builder
	_ = explainPullFailure(&out, pull429, errors.New("exit status 1"))
	got := out.String()
	if !strings.Contains(got, "is signed in to Docker Hub, so the account's own allowance is used up too") {
		t.Errorf("got:\n%s", got)
	}
	if strings.Contains(got, "docker login") {
		t.Errorf("a signed-in user is told to sign in:\n%s", got)
	}
}

func TestPullWithoutSudoSaysPlainDockerLogin(t *testing.T) {
	stubPullWho(t, "ana", false)
	t.Setenv("SUDO_USER", "")
	var out strings.Builder
	_ = explainPullFailure(&out, pull429, errors.New("exit status 1"))
	if !strings.Contains(out.String(), "    docker login\n") {
		t.Errorf("got:\n%s", out.String())
	}
}

func TestPullRefusedOnAnotherRegistryNamesIt(t *testing.T) {
	stubPullWho(t, "falconpulsar", false)
	t.Setenv("SUDO_USER", "")
	raw := `Error response from daemon: failed to resolve reference "registry.example.com:5000/fp/core:latest": unauthorized: authentication required`
	var out strings.Builder
	err := explainPullFailure(&out, raw, errors.New("exit status 1"))
	got := out.String()
	if !strings.Contains(got, "registry.example.com:5000 refused the download: unauthorized.") ||
		!strings.Contains(got, "    docker login registry.example.com:5000\n") {
		t.Errorf("got:\n%s", got)
	}
	if err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("err = %v", err)
	}
}

func TestPullFailureThatIsNotTheRegistryKeepsDockersWords(t *testing.T) {
	stubPullWho(t, "falconpulsar", false)
	var out strings.Builder
	err := explainPullFailure(&out, "[+] pull 7/7\nno space left on device\n", errors.New("exit status 1"))
	if out.Len() != 0 {
		t.Errorf("explained a failure that is not the registry's:\n%s", out.String())
	}
	if err == nil || err.Error() != "docker compose pull failed: exit status 1" {
		t.Errorf("err = %v", err)
	}
}

func TestDockerConfigSignedInReadsOnlyTheNames(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	if dockerConfigSignedIn(cfg, "docker.io") {
		t.Fatal("no config file counted as signed in")
	}
	_ = os.WriteFile(cfg, []byte(`{"auths":{"https://index.docker.io/v1/":{}}}`), 0o600)
	if !dockerConfigSignedIn(cfg, "docker.io") {
		t.Error("a Docker Hub login was not seen")
	}
	if dockerConfigSignedIn(cfg, "ghcr.io") {
		t.Error("a Docker Hub login counted for another registry")
	}
	_ = os.WriteFile(cfg, []byte(`{"credHelpers":{"ghcr.io":"desktop"}}`), 0o600)
	if !dockerConfigSignedIn(cfg, "ghcr.io") {
		t.Error("a credential helper for the registry was not seen")
	}
}

func TestPullTailKeepsTheEndAndPassesEverythingOn(t *testing.T) {
	var through strings.Builder
	tail := &pullTail{w: &through}
	big := strings.Repeat("x", pullTailMax)
	_, _ = io.WriteString(tail, big)
	_, _ = io.WriteString(tail, "429 Too Many Requests")
	if len(tail.buf) != pullTailMax || !strings.HasSuffix(string(tail.buf), "429 Too Many Requests") {
		t.Errorf("tail kept %d bytes ending %q", len(tail.buf), string(tail.buf[len(tail.buf)-21:]))
	}
	if through.Len() != pullTailMax+21 {
		t.Errorf("passed on %d bytes", through.Len())
	}
}

func TestUpdateExplainsARefusedDownloadAndStopsBeforeUp(t *testing.T) {
	s := newMoveStack(t)
	stubPullWho(t, "falconpulsar", false)
	composeRun = func(_ context.Context, _, stderr io.Writer, args ...string) error {
		step := "compose " + strings.Join(args, " ")
		s.steps = append(s.steps, step)
		if step == "compose pull" {
			_, _ = io.WriteString(stderr, pull429)
			return errors.New("exit status 1")
		}
		return nil
	}
	_, errOut, err := s.apply()
	if err == nil || !strings.Contains(err.Error(), "429 Too Many Requests") {
		t.Fatalf("err = %v", err)
	}
	if s.index("compose up -d") >= 0 {
		t.Error("the services were recreated after a refused download")
	}
	if !strings.Contains(errOut, pull429) {
		t.Error("Docker's own output was not shown")
	}
	if !strings.Contains(errOut, "falconpulsar is not signed in to Docker Hub") {
		t.Errorf("no explanation:\n%s", errOut)
	}
}

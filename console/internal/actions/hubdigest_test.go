// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const hubTestDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// fakeHub answers as Docker Hub does and records every request.
func fakeHub(t *testing.T, status int) *[]string {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/token" {
			if r.URL.Query().Get("scope") != "repository:falconpulsar/core:pull" || r.Header.Get("Authorization") != "" {
				t.Errorf("token request: %s, Authorization %q", r.URL, r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"token":"t"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer t" || !strings.HasPrefix(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json") {
			t.Errorf("manifest request headers: %v", r.Header)
		}
		w.Header().Set("Docker-Content-Digest", hubTestDigest)
		w.WriteHeader(status)
	}))
	keepR, keepT := hubRegistryURL, hubTokenURL
	hubRegistryURL, hubTokenURL = srv.URL, srv.URL+"/token"
	t.Cleanup(func() { hubRegistryURL, hubTokenURL = keepR, keepT; srv.Close() })
	return &seen
}

func TestHubDigestNeverReadsAManifest(t *testing.T) {
	seen := fakeHub(t, http.StatusOK)
	d, kind, raw := remoteManifestDigest(context.Background(), &hubProbe{}, "falconpulsar/core:latest")
	if d != hubTestDigest || kind != "" || raw != "" {
		t.Fatalf("got %q, %q, %q", d, kind, raw)
	}
	want := "GET /token,HEAD /v2/falconpulsar/core/manifests/latest"
	if got := strings.Join(*seen, ","); got != want {
		t.Errorf("requests = %s, want %s (a GET of a manifest is a counted download)", got, want)
	}
}

func TestHubLimitedAndNotSignedIn(t *testing.T) {
	seen := fakeHub(t, http.StatusTooManyRequests)
	stubPullWho(t, "operator", false)
	d, kind, raw := remoteManifestDigest(context.Background(), &hubProbe{}, "docker.io/falconpulsar/core:latest")
	if d != "" || kind != "rate_limited" || RegistryErrorReason(raw) != "429 Too Many Requests" {
		t.Errorf("got %q, %q, %q", d, kind, raw)
	}
	if len(*seen) != 2 {
		t.Errorf("requests = %v", *seen)
	}
}

func TestHubGivesNoAnswer(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusBadGateway} {
		fakeHub(t, status)
		if d, limited := (&hubProbe{}).digest(context.Background(), "falconpulsar/core:latest"); d != "" || limited {
			t.Errorf("status %d: got %q, %v; Docker is to be asked", status, d, limited)
		}
	}
}

func TestHubOutOfReachIsAskedOnce(t *testing.T) {
	fakeHub(t, http.StatusOK)
	hubTokenURL = "http://127.0.0.1:1/token"
	p := &hubProbe{}
	p.digest(context.Background(), "falconpulsar/core:latest")
	if !p.silent {
		t.Error("a machine with no way to Docker Hub waits once per image")
	}
}

func TestHubRepoTag(t *testing.T) {
	for ref, want := range map[string]string{
		"falconpulsar/core:latest":                 "falconpulsar/core latest",
		"docker.io/falconpulsar/ui:v0.1.4-alpha.3": "falconpulsar/ui v0.1.4-alpha.3",
		"falconpulsar/core":                        "falconpulsar/core latest",
		"postgres:16-alpine":                       "library/postgres 16-alpine",
		"registry.example.com/fp/core:latest":      "",
		"localhost:5000/fp/core:latest":            "",
		"falconpulsar/core@" + hubTestDigest:       "",
		"falconpulsar/../x:latest":                 "",
		"falconpulsar/core:la/test":                "",
	} {
		repo, tag, ok := hubRepoTag(ref)
		got := ""
		if ok {
			got = repo + " " + tag
		}
		if got != want {
			t.Errorf("hubRepoTag(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestAdviceNamesWhoAsked(t *testing.T) {
	keep := adviceRunner
	t.Cleanup(func() { adviceRunner = keep })
	t.Setenv("SUDO_USER", "")
	t.Setenv("FP_HOME", t.TempDir())
	other := Runner{Home: "/home/falconpulsar", Owner: "falconpulsar", OwnerUID: 990, Me: "operator", MyUID: 1000, Exe: "/usr/local/bin/fp"}
	own := other
	own.MyUID = 990

	for _, c := range []struct {
		name     string
		who      string
		signedIn bool
		run      Runner
		text     string
		command  string
	}{
		{"another account's stack", "operator", false, other, "fp asked as operator, which is not signed in to Docker Hub", other.AsOwner("update")},
		{"its own stack", "falconpulsar", false, own, "sign that account in", "docker login"},
		{"signed in", "falconpulsar", true, own, "that account's allowance is used up", ""},
	} {
		stubPullWho(t, c.who, c.signedIn)
		adviceRunner = func() (Runner, bool) { return c.run, true }
		got := UpdateCheckResult{}.Advice("rate_limited")
		if !strings.Contains(got.Text, c.text) || got.Command != c.command {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	if got := (UpdateCheckResult{}).Advice("tls"); got.Text != RegistryAdvice("tls") || got.Command != "" {
		t.Errorf("tls: %+v", got)
	}
}

func TestWrapCommandStaysOneCommand(t *testing.T) {
	cmd := "sudo -u falconpulsar -H env FP_HOME=/home/falconpulsar /usr/local/bin/fp update"
	lines := WrapCommand(cmd, 40)
	if len(lines) < 2 {
		t.Fatalf("not wrapped: %q", lines)
	}
	for _, l := range lines {
		if len(l) > 40 {
			t.Errorf("%d wide: %q", len(l), l)
		}
	}
	if got := strings.ReplaceAll(strings.Join(lines, "\n"), " \\\n", " "); got != cmd {
		t.Errorf("pasted back: %q", got)
	}
}

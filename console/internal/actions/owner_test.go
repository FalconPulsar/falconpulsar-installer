// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import (
	"strings"
	"testing"
)

func TestNoticeForAnOperatorWhoDoesNotOwnTheStack(t *testing.T) {
	r := Runner{Home: "/home/falconpulsar", Owner: "falconpulsar", OwnerUID: 982, Me: "operator", MyUID: 1001,
		DockerGroup: true, Exe: "/home/falconpulsar/bin/fp"}
	title, body := r.Notice()
	if title != "This stack belongs to falconpulsar" {
		t.Errorf("title = %q", title)
	}
	for _, want := range []string{
		"installed with sudo", "you are operator", "not as root",
		"sudo -u falconpulsar -g docker -H env FP_HOME=/home/falconpulsar /home/falconpulsar/bin/fp update --apply",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the notice lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "sudo FP_HOME") || strings.Contains(body, "sudo /") {
		t.Errorf("the notice has a line that runs fp as root:\n%s", body)
	}
}

func TestNoticeWhenFpRunsAsRoot(t *testing.T) {
	r := Runner{Home: "/home/falconpulsar", Owner: "falconpulsar", OwnerUID: 982, Me: "root", MyUID: 0, Exe: "/home/falconpulsar/bin/fp"}
	title, body := r.Notice()
	if title != "fp is running as root" {
		t.Errorf("title = %q", title)
	}
	if !strings.Contains(body, "sudo -u falconpulsar -H env FP_HOME=/home/falconpulsar /home/falconpulsar/bin/fp <command>") {
		t.Errorf("the notice lacks the line to type:\n%s", body)
	}
}

func TestNoticeForAStackInstalledAsRoot(t *testing.T) {
	r := Runner{Home: "/root/falconpulsar", Owner: "root", OwnerUID: 0, Me: "root", MyUID: 0}
	title, body := r.Notice()
	if title != "This stack was installed as root" || !strings.Contains(body, "an account of its own") {
		t.Errorf("%q\n%s", title, body)
	}
}

func TestNoNoticeForTheStacksOwnAccount(t *testing.T) {
	r := Runner{Home: "/home/falconpulsar", Owner: "falconpulsar", OwnerUID: 982, Me: "falconpulsar", MyUID: 982}
	if title, body := r.Notice(); title != "" || body != "" {
		t.Errorf("the owner was told something: %q %q", title, body)
	}
}

func TestShellWord(t *testing.T) {
	for in, want := range map[string]string{
		"/home/falconpulsar/bin/fp": "/home/falconpulsar/bin/fp",
		"/home/a b/fp":              "'/home/a b/fp'",
		"/home/it's/fp":             `'/home/it'\''s/fp'`,
		"":                          "''",
	} {
		if got := ShellWord(in); got != want {
			t.Errorf("ShellWord(%q) = %q, want %q", in, got, want)
		}
	}
}

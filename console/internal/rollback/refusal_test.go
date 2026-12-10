// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import (
	"bytes"
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
)

// An fp run by an account that may not write the rollback folder refuses the
// update. It prints no warning about a folder it never made, and the refusal
// is the command to type.
func TestAFolderFpMayNotWriteRefusesWithTheCommand(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs an account that file modes hold for")
	}
	f, w := newFake(t)
	var warned bytes.Buffer
	w.stderr = &warned
	root := w.root()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })

	_, err := w.capture(context.Background(), ApplyOptions{}, ScopeConfig)
	if err == nil {
		t.Fatal("the update went on without a point")
	}
	msg := err.Error()
	for _, want := range []string{"belongs to", "this fp runs as", "sudo FP_HOME=" + w.home + " ", " update --apply", "nothing was changed"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "the stack's owner (") {
		t.Errorf("the refusal still leaves the command to the reader:\n%s", msg)
	}
	if warned.Len() != 0 {
		t.Errorf("a warning about a point that was never made:\n%s", warned.String())
	}
	for ref := range f.images {
		if strings.Contains(ref, TagPrefix) {
			t.Errorf("%s left behind", ref)
		}
	}
}

// Another failure keeps its own words: the command would not help.
func TestAnotherFailureKeepsItsOwnWords(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file in the folder's place is refused differently")
	}
	_, w := newFake(t)
	var warned bytes.Buffer
	w.stderr = &warned
	if err := os.WriteFile(w.root(), []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := w.capture(context.Background(), ApplyOptions{}, ScopeConfig)
	if err == nil || strings.Contains(err.Error(), "sudo") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("err = %v", err)
	}
	if warned.Len() != 0 {
		t.Errorf("a warning about a point that was never made:\n%s", warned.String())
	}
}

func TestShellWord(t *testing.T) {
	for in, want := range map[string]string{
		"/home/falconpulsar/bin/fp": "/home/falconpulsar/bin/fp",
		"/home/a b/fp":              "'/home/a b/fp'",
		"/home/it's/fp":             `'/home/it'\''s/fp'`,
		"":                          "''",
	} {
		if got := shellWord(in); got != want {
			t.Errorf("shellWord(%q) = %q, want %q", in, got, want)
		}
	}
}

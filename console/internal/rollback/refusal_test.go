// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/actions"
)

// An fp that may not write the rollback folder refuses the update, and prints
// no warning about a folder it never made.
func TestAFolderFpMayNotWriteRefusesAndWarnsOfNothing(t *testing.T) {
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
	if !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("err = %v", err)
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

// Run by an account the stack does not belong to, the refusal is the line to
// type: fp as the stack's account, never as root.
func TestTheRefusalForAnotherAccountIsTheLineToType(t *testing.T) {
	r := actions.Runner{Home: "/home/falconpulsar", Owner: "falconpulsar", OwnerUID: 982, Me: "operator", MyUID: 1001,
		DockerGroup: true, Exe: "/home/falconpulsar/bin/fp"}
	denied := &fs.PathError{Op: "mkdir", Path: "/home/falconpulsar/rollback/x", Err: fs.ErrPermission}
	msg := refusalFor(r, true, "/home/falconpulsar/rollback", "/home/falconpulsar/rollback/x", denied).Error()
	for _, want := range []string{
		"/home/falconpulsar/rollback belongs to falconpulsar, and this fp runs as operator",
		"as falconpulsar, not as root",
		"sudo -u falconpulsar -g docker -H env FP_HOME=/home/falconpulsar /home/falconpulsar/bin/fp update --apply",
		"nothing was changed",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, msg)
		}
	}
	// The stack's own account, and root, get the failure's own words.
	for _, same := range []actions.Runner{
		{Owner: "falconpulsar", OwnerUID: 982, Me: "falconpulsar", MyUID: 982},
		{Owner: "falconpulsar", OwnerUID: 982, Me: "root", MyUID: 0},
	} {
		if msg := refusalFor(same, true, "/r", "/r/x", denied).Error(); strings.Contains(msg, "sudo") {
			t.Errorf("%s was sent to sudo:\n%s", same.Me, msg)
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

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"strconv"
)

// cannotKeep is the refusal for a point whose folder could not be made.
//
// The usual cause is an fp run by an account that does not own the stack's
// folder: the rollback folder is the owner's alone (0700), so another account
// can neither read it nor write in it. That refusal names who owns the folder,
// who is running fp, and the one command that works. Run with sudo, fp hands
// the point to the stack's owner (giveToStackOwner).
func (w world) cannotKeep(dir string, err error) error {
	if errors.Is(err, fs.ErrPermission) && os.Geteuid() > 0 {
		if owner := ownerName(w.home); owner != "" {
			return fmt.Errorf("cannot keep a rollback point: %s belongs to %s, and this fp runs as %s. "+
				"Run the update with sudo, which leaves the point to %s:\n\n    %s\n\n(nothing was changed)",
				w.root(), owner, currentName(), owner, sudoCommand(w.home))
		}
	}
	return fmt.Errorf("cannot keep a rollback point in %s: %w (nothing was changed)", dir, err)
}

// sudoCommand is the update, as the line to type. It names the stack's folder
// and this fp by their paths: sudo passes neither FP_HOME nor, as a rule, the
// caller's PATH.
func sudoCommand(home string) string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		exe = "fp"
	}
	return fmt.Sprintf("sudo FP_HOME=%s %s update --apply", shellWord(home), shellWord(exe))
}

// shellWord quotes a path for a POSIX shell when it needs it.
func shellWord(s string) string {
	for _, r := range s {
		ok := r == '/' || r == '.' || r == '-' || r == '_' || r == '+' || r == ':' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			q := "'"
			for _, c := range s {
				if c == '\'' {
					q += `'\''`
				} else {
					q += string(c)
				}
			}
			return q + "'"
		}
	}
	if s == "" {
		return "''"
	}
	return s
}

// ownerName is the account that owns path: its name, its number when the
// number has no name here, "" when the owner cannot be read (Windows).
func ownerName(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	uid, _ := fileOwner(st)
	if uid < 0 {
		return ""
	}
	return nameOf(strconv.Itoa(uid))
}

func currentName() string { return nameOf(strconv.Itoa(os.Geteuid())) }

func nameOf(uid string) string {
	if u, err := user.LookupId(uid); err == nil && u.Username != "" {
		return u.Username
	}
	return "uid " + uid
}

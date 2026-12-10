// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
)

// A stack installed with sudo (every native Linux install) belongs to an
// account of its own, and the person who installed it works from another
// login, in that account's group and in Docker's. That login reads the stack
// and writes nothing in it; root writes files the stack's account cannot read
// later. fp is meant to run as the account the stack belongs to, and never as
// root. Who is the other account is said here, with the line to type; nothing
// here changes what fp may do.

// Runner describes who runs fp and who the stack belongs to.
type Runner struct {
	Home     string
	Owner    string // the account the stack's folder belongs to
	OwnerUID int
	Me       string // the account running fp
	MyUID    int
	// DockerGroup: the stack's account is not in Docker's group, so the line
	// to type names that group (sudo -g), as the installer's own lines do.
	DockerGroup bool
	Exe         string // this fp, by its path
}

// CurrentRunner reads who runs fp and who owns the stack at home. ok is false
// where the question has no answer: Windows, or a stack that is not there.
func CurrentRunner(home string) (r Runner, ok bool) {
	st, err := os.Stat(home)
	if err != nil {
		return r, false
	}
	uid := ownerUID(st)
	if uid < 0 {
		return r, false
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		exe = "fp"
	}
	r = Runner{
		Home: home, OwnerUID: uid, Owner: accountName(uid),
		MyUID: os.Geteuid(), Me: accountName(os.Geteuid()), Exe: exe,
	}
	r.DockerGroup = needsDockerGroup(uid)
	return r, true
}

func accountName(uid int) string {
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil && u.Username != "" {
		return u.Username
	}
	return "uid " + strconv.Itoa(uid)
}

// needsDockerGroup: a docker group exists and the account is not in it.
func needsDockerGroup(uid int) bool {
	g, err := user.LookupGroup("docker")
	if err != nil {
		return false
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return false
	}
	ids, err := u.GroupIds()
	if err != nil {
		return false
	}
	for _, id := range ids {
		if id == g.Gid {
			return false
		}
	}
	return true
}

// Mismatch reports whether fp runs as another account than the stack's.
func (r Runner) Mismatch() bool { return r.MyUID != r.OwnerUID }

// AsOwner is an fp command as the line to type so that it runs as the stack's
// account, and not as root. It names the stack's folder and this fp by their
// paths: sudo passes neither FP_HOME nor, as a rule, the caller's PATH.
func (r Runner) AsOwner(args string) string {
	group := ""
	if r.DockerGroup {
		group = " -g docker"
	}
	return fmt.Sprintf("sudo -u %s%s -H env FP_HOME=%s %s %s",
		ShellWord(r.Owner), group, ShellWord(r.Home), ShellWord(r.Exe), args)
}

// Notice is what fp says when it does not run as the stack's account: a title
// and a body, or two empty strings when there is nothing to say.
func (r Runner) Notice() (title, body string) {
	switch {
	case r.MyUID == 0 && r.OwnerUID == 0:
		return "This stack was installed as root",
			"Its files belong to root, so everything fp does here runs as root.\n\n" +
				"FalconPulsar is meant to belong to an ordinary account. The Linux installer, " +
				"run with sudo from your own login, gives the stack an account of its own."
	case r.MyUID == 0:
		return "fp is running as root",
			fmt.Sprintf("This stack belongs to the %s account. Files that root writes in it are files %s cannot read later.\n\n"+
				"Run fp as %s, not as root:\n\n  %s", r.Owner, r.Owner, r.Owner, r.AsOwner("<command>"))
	case r.Mismatch():
		return fmt.Sprintf("This stack belongs to %s", r.Owner),
			fmt.Sprintf("This stack was installed with sudo. Its files belong to the %s account, and you are %s.\n\n"+
				"From your login: status, logs, start, stop and restart.\n\n"+
				"Update, rollback, backup, restore and cleanup write the stack's files. Run them as %s, not as root:\n\n  %s",
				r.Owner, r.Me, r.Owner, r.AsOwner("update --apply"))
	}
	return "", ""
}

// OwnerNotice is Notice for the stack fp works on.
func OwnerNotice() (title, body string) {
	r, ok := CurrentRunner(HomeDir())
	if !ok {
		return "", ""
	}
	return r.Notice()
}

// ShellWord quotes a word for a POSIX shell when it needs it.
func ShellWord(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		ok := r == '/' || r == '.' || r == '-' || r == '_' || r == '+' || r == ':' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

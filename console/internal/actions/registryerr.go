// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import (
	"fmt"
	"regexp"
	"strings"
)

// What a failed registry probe is shown as. Docker's error for one image is a
// long line that starts with the request's URL and ends with the part that
// matters (the HTTP status); a window narrower than the line used to cut that
// part off, and seven rows repeated the same line. So each row carries the
// short reason, and the whole first error is printed once, wrapped, with what
// to do about it.

// httpStatusRe finds the HTTP status docker puts after the request URL, as in
// "…/manifests/latest: 429 Too Many Requests".
var httpStatusRe = regexp.MustCompile(`: ([1-5][0-9]{2} [A-Za-z][A-Za-z '-]*)`)

// RegistryErrorReason is the short reason inside a raw registry error: the
// HTTP status when docker reported one ("429 Too Many Requests"), otherwise
// the first line without docker's "ERROR:" prefix.
func RegistryErrorReason(raw string) string {
	if m := httpStatusRe.FindStringSubmatch(raw); m != nil {
		return strings.TrimSpace(m[1])
	}
	first, _, _ := strings.Cut(strings.TrimSpace(raw), "\n")
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(first), "ERROR:"))
}

// RegistryAdvice says what to do about one kind of registry failure (the
// kinds classifyRegistryError returns).
func RegistryAdvice(kind string) string {
	switch kind {
	case "rate_limited":
		return "The registry is limiting requests from this network address. Wait about an hour and retry, or run `docker login` as the user who runs fp so this machine gets its own allowance."
	case "auth":
		return "The registry refused the credentials. Run `docker login` again as the user who runs fp."
	case "unreachable":
		return "The registry could not be reached. Check the network, DNS and any proxy Docker is set to use."
	case "tls":
		return "The registry's certificate was not accepted. A proxy that inspects TLS is the usual cause."
	case "not_found":
		return "The image or tag does not exist in that registry. Check FP_REGISTRY and FP_VERSION in the stack's .env."
	default:
		return "The registry answered with a status fp has no name for; it is at the end of the error above. A proxy or firewall between this machine and the registry is a common cause."
	}
}

// Advice is what to do about a failed check, and the line to type for it
// (empty when there is none).
type Advice struct {
	Text    string
	Command string
}

// Stand-in, so tests decide who runs fp and who the stack belongs to.
var adviceRunner = func() (Runner, bool) { return CurrentRunner(HomeDir()) }

// Advice says what to do about one kind of failure of this check. A limit is
// a question of who asked: a sign-in belongs to one account on this machine,
// so the account fp runs as is named, and whether it is signed in.
func (r UpdateCheckResult) Advice(kind string) Advice {
	if kind != "rate_limited" {
		return Advice{Text: RegistryAdvice(kind)}
	}
	host := pullRegistryHost("")
	name := registryName(host)
	who := pullUser()
	if who == "" {
		who = "the user running fp"
	}
	if pullSignedIn(host) {
		return Advice{Text: fmt.Sprintf("fp asked as %s, which is signed in to %s, so that account's allowance is used up too. Wait about an hour and retry.", who, name)}
	}
	text := fmt.Sprintf("fp asked as %s, which is not signed in to %s on this machine, so the request counts against the network address, with every other machine behind it. ", who, name)
	if run, ok := adviceRunner(); ok && run.Mismatch() && run.OwnerUID != 0 {
		return Advice{
			Text:    text + fmt.Sprintf("This stack belongs to the %s account. Run fp as that account, whose sign-in is its own:", run.Owner),
			Command: run.AsOwner("update"),
		}
	}
	return Advice{
		Text:    text + "Wait about an hour and retry, or sign that account in:",
		Command: loginCommand(who, host),
	}
}

// WrapCommand breaks a command at spaces into lines of at most width, each
// but the last ending in a backslash, so that what is copied from a narrow
// panel is still one command.
func WrapCommand(cmd string, width int) []string {
	lines := WrapText(cmd, width-2)
	for i := 0; i < len(lines)-1; i++ {
		lines[i] += ` \`
	}
	return lines
}

// FirstError returns the first failed component's kind and raw error, or two
// empty strings when no probe failed.
func (r UpdateCheckResult) FirstError() (kind, raw string) {
	for _, c := range r.Components {
		if c.ErrorKind != "" {
			return c.ErrorKind, c.Error
		}
	}
	return "", ""
}

// ErrorKinds lists the distinct failure kinds among the components, in the
// order they first appear.
func (r UpdateCheckResult) ErrorKinds() []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range r.Components {
		if c.ErrorKind != "" && !seen[c.ErrorKind] {
			seen[c.ErrorKind] = true
			out = append(out, c.ErrorKind)
		}
	}
	return out
}

// WrapText breaks s into lines of at most width characters, at spaces where
// it can; a word longer than width (a URL) is cut. Existing line breaks are
// kept.
func WrapText(s string, width int) []string {
	if width < 8 {
		width = 8
	}
	var out []string
	for _, para := range strings.Split(strings.TrimSpace(s), "\n") {
		line := ""
		for _, word := range strings.Fields(para) {
			for len([]rune(word)) > width {
				if line != "" {
					out = append(out, line)
					line = ""
				}
				r := []rune(word)
				out = append(out, string(r[:width]))
				word = string(r[width:])
			}
			switch {
			case line == "":
				line = word
			case len([]rune(line))+1+len([]rune(word)) <= width:
				line += " " + word
			default:
				out = append(out, line)
				line = word
			}
		}
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// NameWidth is the column width that fits every component's name (and the
// host components'), never less than 18, so one long name does not push its
// own row out of line.
func (r UpdateCheckResult) NameWidth() int {
	w := 18
	for _, c := range r.Components {
		if len(c.Name) > w {
			w = len(c.Name)
		}
	}
	for _, h := range r.HostComponents {
		if len(h.Name) > w {
			w = len(h.Name)
		}
	}
	return w
}

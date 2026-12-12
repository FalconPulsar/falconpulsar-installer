// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
)

// What `fp update --apply` says when the images cannot be downloaded. Docker's
// own error is one long line per image ("failed to resolve reference … 429 Too
// Many Requests"); it says what the registry answered, not what to do. So the
// pull keeps the end of what Docker wrote, and when it fails fp says the
// reason, what it means, and the command that fixes it, for the user who runs
// fp.

// pullTail keeps the last bytes Docker wrote while passing everything through,
// so the progress still shows and the failure can still be read afterwards.
type pullTail struct {
	w   io.Writer
	buf []byte
}

const pullTailMax = 16 << 10

func (t *pullTail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > pullTailMax {
		t.buf = t.buf[len(t.buf)-pullTailMax:]
	}
	if t.w == nil {
		return len(p), nil
	}
	return t.w.Write(p)
}

// Stand-ins, so tests decide who runs fp and whether that user is signed in.
var (
	pullUser = func() string {
		if u, err := user.Current(); err == nil {
			return u.Username
		}
		return ""
	}
	// pullSignedIn reports whether the user running fp has a sign-in for the
	// registry host in Docker's config (a stored login or a credential
	// helper for it). Only the names are read, never a credential.
	pullSignedIn = func(host string) bool { return dockerConfigSignedIn(dockerConfigPath(), host) }
)

func dockerConfigPath() string {
	if d := os.Getenv("DOCKER_CONFIG"); d != "" {
		return filepath.Join(d, "config.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".docker", "config.json")
}

// dockerConfigSignedIn reads only the keys of "auths" and "credHelpers".
func dockerConfigSignedIn(path, host string) bool {
	if path == "" {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cfg struct {
		Auths       map[string]json.RawMessage `json:"auths"`
		CredHelpers map[string]string          `json:"credHelpers"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return false
	}
	for _, key := range registryConfigKeys(host) {
		if _, ok := cfg.Auths[key]; ok {
			return true
		}
		if _, ok := cfg.CredHelpers[key]; ok {
			return true
		}
	}
	return false
}

// registryConfigKeys are the names Docker files a registry's sign-in under.
func registryConfigKeys(host string) []string {
	if host == "docker.io" {
		return []string{"https://index.docker.io/v1/", "index.docker.io", "docker.io", "registry-1.docker.io"}
	}
	return []string{host, "https://" + host}
}

var pullRefRe = regexp.MustCompile(`reference "([^"]+)"`)

// pullRegistryHost is the registry an image reference names; a reference
// with no host in it is on Docker Hub.
func pullRegistryHost(raw string) string {
	ref := ""
	if m := pullRefRe.FindStringSubmatch(raw); m != nil {
		ref = m[1]
	} else {
		ref = envFromDotEnv("FP_REGISTRY")
	}
	first, _, found := strings.Cut(ref, "/")
	if found && (strings.ContainsAny(first, ".:") || first == "localhost") {
		if first == "index.docker.io" || first == "registry-1.docker.io" {
			return "docker.io"
		}
		return first
	}
	return "docker.io"
}

func registryName(host string) string {
	if host == "docker.io" {
		return "Docker Hub"
	}
	return host
}

// loginCommand is the command that signs the user running fp in: through sudo
// when fp was started with sudo, as it is for a service user.
func loginCommand(who, host string) string {
	cmd := "docker login"
	if host != "docker.io" {
		cmd += " " + host
	}
	if os.Getenv("SUDO_USER") != "" && who != "" && who != os.Getenv("SUDO_USER") {
		return "sudo -u " + who + " -H " + cmd
	}
	return cmd
}

// explainPullFailure writes what a failed pull means and returns the short
// error the update fails with.
// A failure that is not one of the registry's known answers (a full disk, a
// broken compose file) keeps Docker's own words, which are above it.
func explainPullFailure(w io.Writer, raw string, pullErr error) error {
	kind := classifyRegistryError(raw)
	if kind == "other" {
		return fmt.Errorf("docker compose pull failed: %w", pullErr)
	}
	reason := registryStatusIn(raw, kind)
	host := pullRegistryHost(raw)
	name := registryName(host)
	who := pullUser()
	signedIn := pullSignedIn(host)
	whoSays := who
	if whoSays == "" {
		whoSays = "The user running fp"
	}

	fmt.Fprintf(w, "\n%s refused the download: %s.\n", name, reason)
	switch kind {
	case "rate_limited":
		fmt.Fprintf(w, "  %s limits downloads by the network address this machine reaches the internet from; every machine behind that address counts, not only this one.\n", name)
		if signedIn {
			fmt.Fprintf(w, "  %s is signed in to %s, so the account's own allowance is used up too. Wait about an hour and run the update again.\n", whoSays, name)
		} else {
			fmt.Fprintf(w, "  %s is not signed in to %s on this machine, so its downloads count against that shared address. Sign it in, and they count against your account instead:\n", whoSays, name)
			fmt.Fprintf(w, "    %s\n", loginCommand(who, host))
			fmt.Fprintln(w, "  Or wait about an hour and run the update again.")
		}
	case "auth":
		if signedIn {
			fmt.Fprintf(w, "  %s's sign-in for %s was refused. Sign in again:\n", whoSays, name)
		} else {
			fmt.Fprintf(w, "  %s is not signed in to %s on this machine, and these images need a sign-in:\n", whoSays, name)
		}
		fmt.Fprintf(w, "    %s\n", loginCommand(who, host))
	default:
		fmt.Fprintf(w, "  %s\n", RegistryAdvice(kind))
	}
	fmt.Fprintln(w, "The download changed nothing: the services still run the images they ran before.")
	return fmt.Errorf("the images could not be downloaded: %s", reason)
}

// registryStatusIn is the short reason in Docker's output: the HTTP status
// when there is one, otherwise the kind in words. Docker's output also holds
// progress lines, so its first line is not the reason.
func registryStatusIn(raw, kind string) string {
	if m := httpStatusRe.FindStringSubmatch(raw); m != nil {
		return strings.TrimSpace(m[1])
	}
	switch kind {
	case "rate_limited":
		return "too many requests"
	case "auth":
		return "unauthorized"
	case "not_found":
		return "image not found"
	case "tls":
		return "certificate not accepted"
	default:
		return "registry unreachable"
	}
}

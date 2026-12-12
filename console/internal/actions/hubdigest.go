// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Asking Docker Hub which version a tag has, without spending a download.
//
// Docker Hub allows an address that is not signed in 100 downloads an hour,
// and counts every manifest that is read (GET) as one. `docker buildx
// imagetools inspect` reads three per image, so one check of a seven-image
// stack cost 21, and the fifth check within the hour was refused, with every
// other machine behind that address. A HEAD request gives the same digest and
// is not counted.
//
// The question is asked without a sign-in: the images are public, and fp
// reads no credential. Whatever this cannot answer (another registry, a
// private image, a proxy only Docker knows) goes to Docker as before.

// Docker Hub's two addresses. Variables so tests can stand in for them.
var (
	hubRegistryURL = "https://registry-1.docker.io"
	hubTokenURL    = "https://auth.docker.io/token"
)

const hubTimeout = 6 * time.Second

// The kinds of manifest Docker itself asks for, so the digest is the one a
// pull records: the index of a multi-platform image, not one platform's.
const hubManifestTypes = "application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json"

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// hubProbe asks Docker Hub for one check. After a request that got no answer
// it asks no more, so a machine without a way there waits once, not once per
// image.
type hubProbe struct{ silent bool }

// digest returns the digest of ref's tag on Docker Hub. limited is true when
// Docker Hub refused because the address has used up its allowance. With
// neither, the caller asks Docker.
func (p *hubProbe) digest(ctx context.Context, ref string) (digest string, limited bool) {
	repo, tag, ok := hubRepoTag(ref)
	if !ok || p.silent {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, hubTimeout)
	defer cancel()

	q := url.Values{"service": {"registry.docker.io"}, "scope": {"repository:" + repo + ":pull"}}
	res := p.do(ctx, http.MethodGet, hubTokenURL+"?"+q.Encode(), "")
	if res == nil {
		return "", false
	}
	var tok struct {
		Token string `json:"token"`
	}
	err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&tok)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || err != nil || tok.Token == "" {
		return "", false
	}

	res = p.do(ctx, http.MethodHead, hubRegistryURL+"/v2/"+repo+"/manifests/"+tag, tok.Token)
	if res == nil {
		return "", false
	}
	res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		if d := res.Header.Get("Docker-Content-Digest"); digestRe.MatchString(d) {
			return d, false
		}
	case http.StatusTooManyRequests:
		return "", true
	}
	return "", false
}

func (p *hubProbe) do(ctx context.Context, method, target, token string) *http.Response {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", hubManifestTypes)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.silent = true
		return nil
	}
	return res
}

var hubRepoRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_{1,2}|-+|/)[a-z0-9]+)*$`)
var hubTagRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// hubRepoTag splits a reference to a Docker Hub tag. ok is false for another
// registry and for a reference by digest, which has no tag to ask about.
func hubRepoTag(ref string) (repo, tag string, ok bool) {
	if strings.Contains(ref, "@") {
		return "", "", false
	}
	if first, rest, found := strings.Cut(ref, "/"); found {
		switch {
		case first == "docker.io" || first == "index.docker.io" || first == "registry-1.docker.io":
			ref = rest
		case strings.ContainsAny(first, ".:") || first == "localhost":
			return "", "", false
		}
	}
	repo, tag, found := strings.Cut(ref, ":")
	if !found {
		tag = "latest"
	}
	if !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	if !hubRepoRe.MatchString(repo) || !hubTagRe.MatchString(tag) {
		return "", "", false
	}
	return repo, tag, true
}

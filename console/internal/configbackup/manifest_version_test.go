// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package configbackup

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/api"
)

// The manifest names the fp that wrote the backup. It used to carry a literal
// rewritten from the VERSION file, which a release build never touches (the
// tag is linked into cli.Version only), so every released fp wrote the same
// stale version whatever it was.
func TestExportManifestCarriesTheBuildVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FP_HOME", home)
	saved := Version
	t.Cleanup(func() { Version = saved })
	Version = "9.8.7-test.6"

	cli := api.New()
	cli.HTTP = &http.Client{Transport: importTransport(func(req *http.Request) (*http.Response, error) {
		key := strings.TrimPrefix(req.URL.Path, "/api/v1/")
		body := `{"` + key + `":[]}`
		if key == "admin/config-bundle" {
			body = `{}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	archive := filepath.Join(home, "export.fpconfig")
	err := Export(context.Background(), archive, cli, "fixture-admin", "fixture-password")
	var incomplete *IncompleteExportError
	if err != nil && !errors.As(err, &incomplete) {
		t.Fatal(err)
	}
	res, err := Inspect(archive, "fixture-admin", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := res.Manifest["falconpulsar_version"].(string); got != "9.8.7-test.6" {
		t.Fatalf("manifest falconpulsar_version = %q, want the build's version %q", got, "9.8.7-test.6")
	}
}

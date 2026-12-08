// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

// Package configbackup implements the .fpconfig file format — the cross-platform
// FalconPulsar configuration backup. File format (binary) is identical to the
// macOS Swift and Windows C# implementations. See ConfigBackup.swift /
// ConfigBackup.cs in the repo for the authoritative spec.
//
//	[0..3]   Magic = "FPCF"        (4 bytes)
//	[4]      Format version       (1 byte; current: 3, accepts: 1, 2, 3)
//	[5..20]  PBKDF2 salt           (16 bytes)
//	[21..32] AES-GCM nonce         (12 bytes)
//	[33..]   AES-256-GCM ciphertext of the zip payload
//	[tail 16 bytes] GCM tag
//
// Key = PBKDF2-HMAC-SHA256("<user>:<pass>", salt, 100_000, 32)
//
// Payload zip layout:
//
//	manifest.json                ← format_version + fp_version + timestamp + host + platform
//	files/compose.yml            ← docker compose for the FalconPulsar stack
//	files/.env                   ← env vars (may contain secrets)
//	files/gateway.yaml           ← AI Gateway config seed
//	files/ai_config.db           ← AI Gateway providers + models + encrypted keys
//	files/ssr.db                 ← semantic registry + terminology packs
//	files/knowledge.db           ← user-authored knowledge documents
//	files/watches.db             ← watches (what the plant is asked to keep an eye on)
//	files/db_fp-agentics.db      ← AI Engine record, from a stack that kept it in SQLite
//	files/command-center.db      ← Command Center record, likewise
//	files/postgres-schemas.dump  ← the records the AI Engine and Command Center
//	                                keep in the stack's database: one pg_dump
//	                                (custom format) of their schemas, whole.
//	                                manifest.database_schemas names them.
//	api/roles.json               ← GET /api/v1/roles
//	api/users.json               ← GET /api/v1/users
//	api/asset-types.json         ← GET /api/v1/asset-types       (NEW in v2)
//	api/assets.json              ← GET /api/v1/assets
//	api/datasources.json         ← GET /api/v1/datasources
//	api/series.json              ← GET /api/v1/series?include_engineering=true&limit=100000   (NEW in v2)
//	api/mappings.json            ← GET /api/v1/mappings
//	api/relationships.json       ← GET /api/v1/relationships    (NEW in v2)
//	api/annotations.json         ← GET /api/v1/annotations      (NEW in v2)
//	api/config-bundle.json       ← GET /api/v1/admin/config-bundle (NEW in v3)
//	                                the complete-server secrets: user password
//	                                hashes+salts, MFA secrets, API-token
//	                                records, roles, and layout/favorite/label/
//	                                preference KV — applied first on import, and
//	                                the only channel carrying datasource secrets
//	                                (the public list endpoint masks them).
//
// On import the dump's schemas replace the ones in place, which are renamed
// (<schema>_pre_restore_<time>), never dropped; the services that own them
// are stopped for it and started again. An archive that still carries a
// SQLite record for a service whose record is now in the database gets the
// same treatment without a dump: the schema is set aside, empty, so the
// service copies the restored file in on its next start.
//
// Every files/*.db above is snapshotted with VACUUM INTO inside its own
// container: they are opened WAL, so a host-side read misses whatever is still
// in the -wal sidecar. Their directories come from .env (FP_*_DATA_DIR) and are
// never hardcoded, because those are supported relocations.
//
// Format version compatibility:
//
//	v1: 5 sections (users, roles, datasources, mappings, assets). Import still works.
//	v2: adds asset-types, series, relationships, annotations. Imports of v1 files
//	    succeed (the missing sections are skipped silently).
//	v3: adds config-bundle.json. On import it is applied first (restoring
//	    users/roles/tokens/layouts verbatim, with secrets); the users+roles
//	    REST sections are then skipped. A v3 file on a v1/v2-only client is
//	    rejected at the version-byte check.
package configbackup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/actions"
	"github.com/falconpulsar/falconpulsar-installer/console/internal/api"
	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
	"golang.org/x/crypto/pbkdf2"
)

const (
	// FormatVersion is the version this build *writes*. Older versions are
	// still accepted on import (see decrypt() validation).
	//
	// v3 adds api/config-bundle.json — the admin-only "complete server"
	// bundle from GET /api/v1/admin/config-bundle: user password hashes +
	// salts, MFA secrets, API-token records, roles, and the canvas
	// layout/favorite/label/preference KV. It is the ONE class of data that
	// normal REST never returns, so a v3 restore rebuilds a server with the
	// SAME passwords, tokens, MFA, and dashboards. The bundle is applied
	// first on import; when present, the users+roles REST sections are
	// skipped (the bundle already restored them verbatim, with secrets).
	FormatVersion = 3

	// MinReadableFormatVersion is the oldest format we can still decrypt
	// and parse.
	MinReadableFormatVersion = 1

	SaltLen    = 16
	NonceLen   = 12
	TagLen     = 16
	Iterations = 100_000
	KeyLen     = 32
)

var Magic = []byte{0x46, 0x50, 0x43, 0x46} // "FPCF"

// Version is the version of the fp that writes a backup, as its manifest
// names it (falconpulsar_version). The cli package sets it to the version
// `fp --version` prints, which a release build links in from the tag. It is
// not a literal here: a release build cannot reach one, and every released
// fp then wrote the same stale version into its backups.
var Version = "dev"

// ImportSummary reports the per-section outcome of an Import operation.
//
// `Created` counts items that were applied successfully (HTTP 2xx).
// `Skipped` counts items the server rejected with 409 Conflict — these are
// typically already-present items that the import did not overwrite. They
// are not errors in the disaster-recovery sense.
// `Errors` counts items the server rejected with any other 4xx/5xx and any
// network failures. `ErrorDetails` carries the first few error messages
// from those failures for surfacing to the user.
type ImportSummary struct {
	Sections     map[string]SectionStats `json:"sections"`
	TotalCreated int                     `json:"total_created"`
	TotalSkipped int                     `json:"total_skipped"`
	TotalErrors  int                     `json:"total_errors"`
	// SetAside names what the import renamed out of the way in the database
	// (never dropped), for the operator to remove when satisfied.
	SetAside []string `json:"set_aside,omitempty"`
	// UsersNeedPassword names the accounts the import had to create again
	// without their passwords (the backup held none, or Core refused the part
	// that holds them). Nobody can sign in to one until an administrator
	// gives it a new password.
	UsersNeedPassword []string `json:"users_need_password,omitempty"`
}

// Seams for tests: the database is reached through docker.
var (
	dumpServiceSchemas    = databackup.DumpServiceSchemas
	restoreServiceSchemas = databackup.RestoreServiceSchemas
	setServiceSchemaAside = databackup.SetServiceSchemaAside
	postgresRunning       = databackup.PostgresRunning
	stopServices          = databackup.StopServices
	startServices         = databackup.StartServices
)

// databaseWork reads what an archive asks of the database: the schemas its
// dump holds (restore), and the services whose record it carries as a SQLite
// file with no dump for them (legacy: the schema is set aside so the service
// copies the file in). Schema names come from the archive and are checked
// against the ones this installer knows.
func databaseWork(entries map[string]*zip.File) (restore, legacy []string, err error) {
	_, hasDump := entries["files/"+databackup.ConfigSchemasEntry]
	if hasDump {
		var manifest map[string]any
		if f, ok := entries["manifest.json"]; ok {
			raw, rerr := readZipFile(f)
			if rerr != nil {
				return nil, nil, fmt.Errorf("unreadable manifest.json: %w", rerr)
			}
			_ = json.Unmarshal(raw, &manifest)
		}
		names, _ := manifest["database_schemas"].([]any)
		for _, v := range names {
			name, _ := v.(string)
			if _, ok := databackup.KnownServiceSchema(name); !ok {
				return nil, nil, fmt.Errorf("the backup names a database schema this installer does not restore: %q", name)
			}
			restore = append(restore, name)
		}
		if len(restore) == 0 {
			return nil, nil, errors.New("the backup holds a database dump but its manifest does not say which schemas are in it")
		}
	}
	in := func(list []string, name string) bool {
		for _, x := range list {
			if x == name {
				return true
			}
		}
		return false
	}
	for _, s := range databackup.ServiceSchemas {
		if in(restore, s.Schema) {
			continue
		}
		for _, store := range s.LegacyStores {
			if _, ok := entries["files/"+store]; ok {
				legacy = append(legacy, s.Schema)
				break
			}
		}
	}
	return restore, legacy, nil
}

// SectionStats describes the outcome of importing one section of the backup.
type SectionStats struct {
	Created      int      `json:"created"`
	Skipped      int      `json:"skipped"`       // 409 Conflict
	Errors       int      `json:"errors"`        // other failures
	ErrorDetails []string `json:"error_details"` // first 5 error messages
}

func (s ImportSummary) HumanReadable() string {
	if len(s.Sections) == 0 {
		return "Import: nothing applied."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Import complete: %d created, %d skipped (already existed), %d errors.\n",
		s.TotalCreated, s.TotalSkipped, s.TotalErrors)
	if st, ok := s.Sections["config-bundle"]; ok {
		if st.Errors > 0 {
			fmt.Fprintf(&b, "  • %-13s  FAILED — users/passwords/tokens/layouts NOT restored\n", "config-bundle")
			for _, msg := range st.ErrorDetails {
				fmt.Fprintf(&b, "      ! %s\n", msg)
			}
		} else {
			fmt.Fprintf(&b, "  • %-13s  restored (users w/ passwords, MFA, API tokens, roles, layouts)\n", "config-bundle")
		}
	}
	for _, name := range []string{
		"roles", "users", "asset-types", "assets",
		"datasources", "series", "mappings", "relationships", "annotations",
	} {
		st, ok := s.Sections[name]
		if !ok {
			continue
		}
		fmt.Fprintf(&b, "  • %-13s  created=%d  skipped=%d  errors=%d\n",
			name, st.Created, st.Skipped, st.Errors)
		for _, msg := range st.ErrorDetails {
			fmt.Fprintf(&b, "      ! %s\n", msg)
		}
	}
	if st, ok := s.Sections["database"]; ok {
		if st.Errors > 0 {
			fmt.Fprintf(&b, "  • %-13s  FAILED — AI Engine / Command Center records NOT fully restored\n", "database")
			for _, msg := range st.ErrorDetails {
				fmt.Fprintf(&b, "      ! %s\n", msg)
			}
		} else {
			fmt.Fprintf(&b, "  • %-13s  restored (AI Engine / Command Center records)\n", "database")
		}
	}
	if len(s.UsersNeedPassword) > 0 {
		b.WriteString("  These accounts came back without their passwords, and nobody can sign in to\n" +
			"  them yet. An administrator must give each one a new password and its roles:\n")
		for _, u := range s.UsersNeedPassword {
			fmt.Fprintf(&b, "    - %s\n", u)
		}
	}
	if len(s.SetAside) > 0 {
		b.WriteString("  Set aside, not deleted (remove when satisfied):\n")
		for _, a := range s.SetAside {
			fmt.Fprintf(&b, "      %s\n", a)
		}
	}
	return b.String()
}

func deriveKey(user, pass string, salt []byte) []byte {
	return pbkdf2.Key([]byte(user+":"+pass), salt, Iterations, KeyLen, sha256.New)
}

func encrypt(plain []byte, user, pass string) ([]byte, error) {
	salt := make([]byte, SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	nonce := make([]byte, NonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(deriveKey(user, pass, salt))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, plain, nil)
	var out bytes.Buffer
	out.Write(Magic)
	out.WriteByte(FormatVersion)
	out.Write(salt)
	out.Write(nonce)
	out.Write(ct)
	return out.Bytes(), nil
}

func decrypt(data []byte, user, pass string) ([]byte, error) {
	head := 4 + 1 + SaltLen + NonceLen
	if len(data) < head+TagLen {
		return nil, errors.New("file too short")
	}
	if !bytes.Equal(data[:4], Magic) {
		return nil, errors.New("not a FalconPulsar backup file (magic mismatch)")
	}
	// Accept any format version we know how to read. The version byte is
	// authenticated by the GCM tag, so a tampered value would fail decryption
	// later. We just need to reject versions we have no code for.
	if v := data[4]; v < MinReadableFormatVersion || v > FormatVersion {
		return nil, fmt.Errorf("unsupported backup format version %d (this client supports v%d–v%d)",
			v, MinReadableFormatVersion, FormatVersion)
	}
	salt := data[5 : 5+SaltLen]
	nonce := data[5+SaltLen : head]
	ct := data[head:]

	block, err := aes.NewCipher(deriveKey(user, pass, salt))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("decryption failed — wrong admin credentials or corrupted file")
	}
	return plain, nil
}

// Export reads config + API data, zips, encrypts, writes to output.
func Export(ctx context.Context, output string, cli *api.Client, user, pass string) error {
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	// actions.HomeDir honors the FP_HOME override and probes the legacy
	// /home/falconpulsar service-user path — the stack files must come
	// from the real install dir, not blindly from ~/falconpulsar.
	home := actions.HomeDir()

	// What went wrong, and what was actually captured. The manifest used to be
	// written here, BEFORE any harvesting, so it could not record either — and
	// a failed section was replaced by an empty stub, which made a backup that
	// silently contained no datasources indistinguishable from one taken on a
	// stack that has none. These accumulate and the manifest is written last.
	var sectionErrors []string
	var capturedStores []string
	var capturedSections []string

	// config files
	for _, name := range []string{"compose.yml", ".env", "gateway.yaml", "engine-seccomp.json"} {
		p := filepath.Join(home, name)
		if data, err := os.ReadFile(p); err == nil {
			if err := writeZipFile(zw, "files/"+name, data); err != nil {
				return err
			}
		}
	}

	// AI configuration lives outside Core entirely — the gateway's providers,
	// models and (Fernet-encrypted) API keys, its semantic registry and
	// terminology packs, the engine's agents / reports / notification channels.
	// None of it is reachable through the Core REST API above.
	//
	// Two things this must NOT do, both of which it used to:
	//   * find the files under a hardcoded <home>/ai-gateway-data — FP_*_DATA_DIR
	//     are supported relocations, and a relocated stack silently exported no
	//     AI state at all while still reporting success;
	//   * copy them with a host-side read — every one is opened WAL, so recent
	//     writes sit in the -wal sidecar and never reach the archive.
	// LoadEnv resolves the real directories; SnapshotConfigStore goes through
	// VACUUM INTO inside the owning container.
	dbEnv := databackup.LoadEnv(home)
	snapDir, err := os.MkdirTemp("", "fpconfig-snap-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(snapDir)

	for _, store := range databackup.ConfigStores(dbEnv) {
		arcName := "files/" + strings.ReplaceAll(store.Rel, "/", "_")
		dst := filepath.Join(snapDir, strings.ReplaceAll(store.Rel, "/", "_"))

		captured, err := databackup.SnapshotConfigStore(ctx, dbEnv, store, dst)
		if err != nil {
			// A store that exists but could not be snapshotted is a hole in the
			// backup. Record it so the archive cannot pass for complete.
			sectionErrors = append(sectionErrors,
				fmt.Sprintf("%s: %v", store.Rel, err))
			continue
		}
		if !captured {
			continue // not installed on this stack
		}
		data, err := os.ReadFile(dst)
		if err != nil {
			sectionErrors = append(sectionErrors, fmt.Sprintf("%s: %v", store.Rel, err))
			continue
		}
		if err := writeZipFile(zw, arcName, data); err != nil {
			return err
		}
		capturedStores = append(capturedStores, store.Rel)
	}

	// The records the AI Engine and Command Center keep in the stack's
	// database. One dump of their schemas, taken by the database itself as
	// one snapshot. A database that is not running is a hole in the backup,
	// said in the manifest and to the caller like any other.
	var capturedSchemas []string
	{
		var dump bytes.Buffer
		schemas, err := dumpServiceSchemas(ctx, dbEnv, &dump)
		if err != nil {
			sectionErrors = append(sectionErrors, "database: "+err.Error())
		} else if len(schemas) > 0 {
			if err := writeZipFile(zw, "files/"+databackup.ConfigSchemasEntry, dump.Bytes()); err != nil {
				return err
			}
			capturedSchemas = schemas
		}
	}

	// API endpoints harvested as JSON files inside the zip. Order doesn't
	// matter here (we only read; ordering is handled at import time to
	// satisfy parent/child dependencies).
	//
	// IMPORTANT: the Core /api/v1/series endpoint hard-caps page size at
	// server-side `output_max_rows` (default 1000) regardless of the
	// `?limit=` value. We MUST paginate or we silently truncate large
	// installations. The paginated path follows has_more + next_offset
	// from the response envelope. Other endpoints (assets, datasources,
	// mappings, etc.) return everything in one shot today, but we route
	// them through the same helper so they auto-paginate the day Core
	// adds per-endpoint caps. The cost when there's no pagination is one
	// extra round-trip per endpoint.
	for _, ep := range []struct {
		name, path, key string
	}{
		{"roles.json", "/api/v1/roles", "roles"},
		{"users.json", "/api/v1/users", "users"},
		{"asset-types.json", "/api/v1/asset-types", "asset_types"},
		{"assets.json", "/api/v1/assets?include_system=1", "assets"},
		{"datasources.json", "/api/v1/datasources", "datasources"},
		{"series.json", "/api/v1/series?include_engineering=true", "series"},
		{"mappings.json", "/api/v1/mappings", "mappings"},
		{"relationships.json", "/api/v1/relationships", "relationships"},
		{"annotations.json", "/api/v1/annotations", "annotations"},
	} {
		data, err := harvestPaginated(ctx, cli, ep.path, ep.key)
		if err != nil {
			// A section that failed to harvest is NOT written at all. Writing
			// an empty stub made "the server refused this endpoint" look
			// exactly like "this stack has none of these", so a backup missing
			// every datasource imported cleanly and produced an empty plant.
			// Import treats an absent section as "not in this archive" and
			// leaves whatever is already on the target alone.
			sectionErrors = append(sectionErrors, fmt.Sprintf("%s: %v", ep.key, err))
			continue
		}
		if err := writeZipFile(zw, "api/"+ep.name, data); err != nil {
			return err
		}
		capturedSections = append(capturedSections, ep.key)
	}

	// v3: the complete server bundle — password hashes, MFA secrets, API
	// tokens, roles, layouts, favorites, labels, preferences. This is the
	// ONLY source of the secrets a real "restore a server" needs; the whole
	// backup is AES-encrypted so these never touch disk in the clear. A
	// server too old to expose the endpoint (404) simply yields no bundle
	// and the backup degrades to v2 behaviour on import.
	bundleCaptured := false
	if bundle, err := cli.GetRaw(ctx, "/api/v1/admin/config-bundle"); err == nil && len(bundle) > 0 {
		if err := writeZipFile(zw, "api/config-bundle.json", bundle); err != nil {
			return err
		}
		bundleCaptured = true
	} else if err != nil {
		// Without the bundle there are no password hashes and no datasource
		// credentials. That is a materially incomplete backup, not a detail.
		sectionErrors = append(sectionErrors, "config-bundle: "+err.Error())
	}

	// manifest.json, written LAST so it can state what this archive actually
	// contains rather than what the export intended to collect.
	manifest := map[string]any{
		"format_version":       FormatVersion,
		"falconpulsar_version": Version,
		"exported_at":          time.Now().UTC().Format(time.RFC3339),
		"source_host":          hostname(),
		"source_platform":      runtime.GOOS,
		"sections":             capturedSections,
		"config_stores":        capturedStores,
		"database_schemas":     capturedSchemas,
		"bundle":               bundleCaptured,
		"incomplete":           len(sectionErrors) > 0,
		"errors":               sectionErrors,
	}
	mb, _ := json.MarshalIndent(manifest, "", "  ")
	if err := writeZipFile(zw, "manifest.json", mb); err != nil {
		return err
	}

	if err := zw.Close(); err != nil {
		return err
	}
	ct, err := encrypt(zipBuf.Bytes(), user, pass)
	if err != nil {
		return err
	}
	if err := os.WriteFile(output, ct, 0600); err != nil {
		return err
	}

	// The file is written either way — a partial backup beats none — but the
	// caller must not be told this succeeded. Silence here is what let an
	// export missing whole sections pass for a complete one.
	if len(sectionErrors) > 0 {
		return &IncompleteExportError{Written: output, Problems: sectionErrors}
	}
	return nil
}

// IncompleteExportError reports that the archive was written but does not hold
// everything it was asked to. The file is still usable for whatever imported
// cleanly, so this is deliberately not a plain failure.
type IncompleteExportError struct {
	Written  string
	Problems []string
}

func (e *IncompleteExportError) Error() string {
	return fmt.Sprintf("backup written to %s but INCOMPLETE — %d section(s) missing: %s",
		e.Written, len(e.Problems), strings.Join(e.Problems, "; "))
}

// Import decrypts, unzips, and pushes config back to Core.
//
// Returns a non-nil ImportSummary even on partial failure — callers should
// always check the summary to know what was actually applied. A non-nil
// error indicates a fatal pre-flight failure (file unreadable, bad creds,
// invalid archive) that aborted the import before any section ran.
func Import(ctx context.Context, input string, cli *api.Client, user, pass string) (ImportSummary, error) {
	summary := ImportSummary{Sections: map[string]SectionStats{}}

	enc, err := os.ReadFile(input)
	if err != nil {
		return summary, err
	}
	plain, err := decrypt(enc, user, pass)
	if err != nil {
		return summary, err
	}
	zr, err := zip.NewReader(bytes.NewReader(plain), int64(len(plain)))
	if err != nil {
		return summary, fmt.Errorf("invalid archive inside backup: %w", err)
	}
	home := actions.HomeDir()
	_ = os.MkdirAll(home, 0755)

	// Index zip entries by path for easy lookup
	entries := map[string]*zip.File{}
	for _, f := range zr.File {
		entries[f.Name] = f
	}

	// What this archive asks of the database, decided before anything is
	// changed: a dump to load must have a database to load it into.
	restoreSchemas, legacySchemas, err := databaseWork(entries)
	if err != nil {
		return summary, err
	}
	pgEnv := databackup.LoadEnv(home)
	if len(restoreSchemas) > 0 && !postgresRunning(ctx, pgEnv) {
		return summary, errors.New("this backup holds records the AI Engine or Command Center keep in the database, " +
			"but the database is not running; start the stack (fp start) and import again. Nothing was changed")
	}

	// Machine/host-specific .env keys must NOT be transplanted across hosts on
	// restore: they encode absolute host paths and the host uid/gid. A backup
	// taken on one host (e.g. macOS FP_DATA_DIR=/Users/alice/falconpulsar/data)
	// restored onto another (e.g. WSL /home/fpuser/falconpulsar/data) would
	// repoint core's bind mount at a path that doesn't exist on the target ->
	// Docker auto-creates an empty dir -> core sees no database and crash-loops
	// on first-run init. Capture the TARGET's values BEFORE the backup's .env
	// overwrites them; sanitizeRestoredEnv re-applies them below.
	preservedEnv := readEnvValues(filepath.Join(home, ".env"), append(append([]string{}, machineSpecificEnvKeys...), keepIfMissingEnvKeys...))
	// Resolve the target BEFORE extracting the source .env. Keep implicit
	// target defaults too: omitted FP_*_DATA_DIR keys must not adopt source
	// paths and overwrite that installation's databases or WAL sidecars.
	restoreEnv := databackup.LoadEnv(home)
	for key, value := range map[string]string{
		"FP_HOME": home, "FP_DATA_DIR": restoreEnv.CoreDir,
		"FP_GATEWAY_DATA_DIR": restoreEnv.GatewayDir,
		"FP_ENGINE_DATA_DIR":  restoreEnv.EngineDir,
		"FP_COPILOT_DATA_DIR": restoreEnv.CopilotDir,
		"FP_GATEWAY_CONFIG":   filepath.Join(home, "gateway.yaml"),
	} {
		if preservedEnv[key] == "" {
			preservedEnv[key] = value
		}
	}

	// Restore config files (compose.yml, .env, gateway.yaml). These aren't
	// API-driven so failures don't go in the summary; we propagate them as
	// hard errors because they block the stack from running.
	for _, name := range []string{"compose.yml", ".env", "gateway.yaml", "engine-seccomp.json"} {
		if f, ok := entries["files/"+name]; ok {
			if err := extractTo(f, filepath.Join(home, name)); err != nil {
				return summary, err
			}
		}
	}
	// AI configuration stores → back into their real volumes, so providers,
	// models, encrypted keys, the semantic registry and the engine's agents /
	// reports / notification channels all come back.
	//
	// Two things this has to get right:
	//   * the destination comes from LoadEnv, not a hardcoded ai-gateway-data —
	//     otherwise a relocated stack restores into a directory nothing reads;
	//   * the -wal and -shm sidecars beside the destination MUST be removed.
	//     The file is replaced underneath a running container, and a stale WAL
	//     belonging to the OLD database would either be replayed over the
	//     restored one (silently reverting it) or rejected as corrupt.
	// These land while the stack is up; the caller tells the user to restart,
	// which is when the containers actually re-open them.
	for _, store := range databackup.ConfigStores(restoreEnv) {
		arcName := "files/" + strings.ReplaceAll(store.Rel, "/", "_")
		f, ok := entries[arcName]
		if !ok {
			continue
		}
		if store.HostDir == "" {
			continue
		}
		dst := filepath.Join(store.HostDir, store.Rel)
		if err := extractTo(f, dst); err != nil {
			return summary, err
		}
		for _, sidecar := range []string{dst + "-wal", dst + "-shm"} {
			if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
				return summary, fmt.Errorf("removing stale %s: %w", filepath.Base(sidecar), err)
			}
		}
	}
	// The records in the database. The services that own them are stopped
	// for it (one that kept running would go on with what it holds in memory
	// and write into the new record) and started again afterwards.
	if len(restoreSchemas)+len(legacySchemas) > 0 {
		st := SectionStats{}
		fail := func(err error) {
			st.Errors++
			st.ErrorDetails = append(st.ErrorDetails, err.Error())
			summary.TotalErrors++
		}
		if !postgresRunning(ctx, pgEnv) {
			// Only reachable with legacy stores alone (a dump was refused
			// above). A stack with no database reads the SQLite files as it
			// always did; one whose database is merely stopped will not.
			fail(errors.New("the database is not running, so the records it holds for " + strings.Join(legacySchemas, ", ") +
				" were left in place; if this stack keeps those records in the database, the restored SQLite files will NOT be read"))
		} else {
			var containers []string
			for _, name := range append(append([]string{}, restoreSchemas...), legacySchemas...) {
				if s, ok := databackup.KnownServiceSchema(name); ok {
					containers = append(containers, s.Container)
				}
			}
			stopped, err := stopServices(ctx, pgEnv, containers)
			if err != nil {
				fail(fmt.Errorf("stopping the services: %w", err))
			} else {
				if len(restoreSchemas) > 0 {
					rc, oerr := entries["files/"+databackup.ConfigSchemasEntry].Open()
					if oerr != nil {
						fail(oerr)
					} else {
						asides, rerr := restoreServiceSchemas(ctx, pgEnv, rc, restoreSchemas)
						rc.Close()
						if rerr != nil {
							fail(rerr)
						} else {
							st.Created += len(restoreSchemas)
							summary.TotalCreated += len(restoreSchemas)
							summary.SetAside = append(summary.SetAside, asides...)
						}
					}
				}
				for _, name := range legacySchemas {
					aside, aerr := setServiceSchemaAside(ctx, pgEnv, name)
					if aerr != nil {
						fail(aerr)
						continue
					}
					st.Created++
					summary.TotalCreated++
					if aside != "" {
						summary.SetAside = append(summary.SetAside, "schema "+aside+" in database falconpulsar")
					}
				}
			}
			if err := startServices(ctx, stopped); err != nil {
				fail(fmt.Errorf("starting the services again: %w", err))
			}
		}
		summary.Sections["database"] = st
	}

	// Legacy back-compat: a backup taken on a pre-mandatory-gateway install
	// may carry FP_AI_GATEWAY_ENABLED=false. AI is a required component —
	// force the key to true so older fp/tray binaries that still read it
	// never see the stack as AI-disabled. Also re-applies the preserved
	// machine-specific keys captured above.
	sanitizeRestoredEnv(filepath.Join(home, ".env"), preservedEnv)

	// v3: apply the complete server bundle FIRST — it restores users (with
	// their password hashes + MFA), roles, API tokens, and the canvas
	// layout/favorite/label/preference KV verbatim via the admin endpoint.
	// When it applies, the users+roles REST sections below are skipped so a
	// verbatim, password-preserving restore isn't overwritten by the
	// password-less REST create path.
	bundleApplied := false
	var bundleRaw []byte // kept: datasource secrets are applied after the create pass
	if f, ok := entries["api/config-bundle.json"]; ok {
		if raw, err := readZipFile(f); err == nil {
			bundleRaw = raw
			if _, err := cli.PostJSON(ctx, "/api/v1/admin/config-bundle", json.RawMessage(raw)); err == nil {
				bundleApplied = true
				summary.Sections["config-bundle"] = SectionStats{Created: 1}
				summary.TotalCreated++
				// The bundle replaces user UUIDs and role assignments. A token
				// issued before that replacement still refers to the bootstrap
				// identity; authenticate against the restored account before
				// importing the remaining configuration.
				if err := cli.Login(ctx, user, pass); err != nil {
					return summary, fmt.Errorf("configuration bundle restored, but login with the restored administrator failed: %w", err)
				}
			} else {
				summary.Sections["config-bundle"] = SectionStats{
					Errors:       1,
					ErrorDetails: []string{err.Error()},
				}
				summary.TotalErrors++
			}
		}
	}

	// Push API data in dependency order. Each section is applied with
	// per-item retry/skip handling so one bad record doesn't abort the
	// rest. The first 5 error messages per section are retained so the
	// caller can show them in the UI.
	//
	// Dependency order rationale:
	//   roles        — no foreign keys
	//   asset-types  — no foreign keys
	//   users        — references role_id
	//   datasources  — no foreign keys
	//   assets       — references asset_type_id, parent_id
	//   series       — references asset_id
	//   mappings     — references datasource_id + series_id (must come after both)
	//   relationships— references source_asset_id + target_asset_id
	//   annotations  — references series_id
	//
	// Note on v1 backups: missing sections (asset-types, series, relationships,
	// annotations) are silently skipped. The loop just no-ops when the zip
	// entry isn't present.
	for _, ep := range []struct {
		section, file, path string
	}{
		{"roles", "roles.json", "/api/v1/roles"},
		{"asset-types", "asset-types.json", "/api/v1/asset-types"},
		{"users", "users.json", "/api/v1/users"},
		{"datasources", "datasources.json", "/api/v1/datasources"},
		{"assets", "assets.json", "/api/v1/assets"},
		{"series", "series.json", "/api/v1/series"},
		{"mappings", "mappings.json", "/api/v1/mappings"},
		{"relationships", "relationships.json", "/api/v1/relationships"},
		{"annotations", "annotations.json", "/api/v1/annotations"},
	} {
		// When the v3 bundle applied, users + roles were restored verbatim
		// (with password hashes + secrets). Re-running the REST create path
		// for them would only add password-less duplicates / 409s.
		if bundleApplied && (ep.section == "users" || ep.section == "roles") {
			continue
		}
		f, ok := entries["api/"+ep.file]
		if !ok {
			continue
		}
		raw, err := readZipFile(f)
		if err != nil {
			st := summary.Sections[ep.section]
			st.Errors++
			st.ErrorDetails = appendCapped(st.ErrorDetails, "read zip: "+err.Error(), 5)
			summary.Sections[ep.section] = st
			summary.TotalErrors++
			continue
		}
		items := extractItems(raw, ep.section)
		if ep.section == "assets" {
			// GET /api/v1/assets walks the metadata B-tree in sorted BYTE order
			// over "_asset/id/<decimal>", so id 100 comes back before id 95.
			// Restored in that order a child can be POSTed before its parent;
			// Core then auto-creates the parent as a bare placeholder, and the
			// real parent's own POST comes back 409 and is counted as "skipped"
			// — losing its asset_type, properties and status silently.
			items = orderAssetsParentsFirst(items)
		}
		st := summary.Sections[ep.section]

		// Series restore the WHOLE configuration in one bulk call. The single
		// POST /api/v1/series (a) requires an "asset" field the export never
		// emits, and (b) ignores the engineering limits + alarm thresholds.
		// POST /api/v1/series/bulk resolves the asset by path AND applies the
		// limits/thresholds, so the series come back ready to use.
		if ep.section == "series" {
			importSeriesBulk(ctx, cli, items, &st, &summary)
			summary.Sections[ep.section] = st
			continue
		}

		for _, item := range items {
			// Strip server-assigned fields that would conflict on the target.
			// Different servers issue different UUIDs/ids; we want the target
			// to mint fresh ones based on the natural keys (name, path, etc.).
			cleanItem := stripServerIDs(item)
			if ep.section == "datasources" {
				// GET /api/v1/datasources masks password/token/client_key/
				// private_key to "********", and the create handler has no
				// unmask step — so POSTing this straight through would store
				// the mask AS the credential, leaving a datasource that looks
				// configured and cannot authenticate. Drop those keys here and
				// let restoreDatasourceSecrets put the real values back from
				// the admin bundle.
				cleanItem = stripMaskedSecrets(cleanItem)
			}
			if ep.section == "users" {
				cleanItem = userForCreate(cleanItem)
			}
			body, err := cli.PostJSON(ctx, ep.path, cleanItem)
			if err == nil {
				st.Created++
				summary.TotalCreated++
				if ep.section == "users" {
					if obj, _ := cleanItem.(map[string]any); obj != nil {
						if name, _ := obj["username"].(string); name != "" {
							summary.UsersNeedPassword = append(summary.UsersNeedPassword, name)
						}
					}
				}
				continue
			}
			msg := err.Error()
			// PostJSON returns "POST /path: HTTP 409" for conflicts. Core
			// answers an account that is already there (the administrator
			// running this import, at least) with 400 and this sentence.
			if strings.Contains(msg, "HTTP 409") ||
				(ep.section == "users" && strings.Contains(string(body), "Username already exists")) {
				st.Skipped++
				summary.TotalSkipped++
				continue
			}
			st.Errors++
			summary.TotalErrors++
			st.ErrorDetails = appendCapped(st.ErrorDetails, msg, 5)
		}
		summary.Sections[ep.section] = st
	}

	// Datasources were created without their secrets (the public export masks
	// them). Put the real credentials back now that the rows exist.
	restoreDatasourceSecrets(ctx, cli, bundleRaw, &summary)

	return summary, nil
}

// harvestPaginated fetches a list endpoint's contents, walking the
// has_more / next_offset pagination envelope until exhaustion, and
// returns a single JSON document of the form `{"<sectionKey>": [...]}`.
//
// The Core REST API caps each page at `output_max_rows` (default 1000)
// regardless of `?limit=`, so without pagination /api/v1/series silently
// truncated large installations at 1000 entries (the bug that prompted
// this helper).
//
// Behaviour by response shape:
//
//  1. {"<key>":[...], "has_more": true, "next_offset": N}  ← paginate
//  2. {"<key>":[...], "has_more": false}                    ← single page, done
//  3. {"<key>":[...]} with no has_more field                ← single page, done
//  4. {"items":[...]}                                       ← single page, done
//  5. [...]                                                 ← bare array, done
//
// Per-page size is set to `pageLimit` (we use 1000, the server's default
// cap). If the server allows higher, the offset arithmetic still works.
// If the server clamps lower, has_more keeps us advancing correctly.
//
// Safety stop: at most 10_000 iterations so a buggy server that returns
// has_more=true forever can't lock the export.
func harvestPaginated(ctx context.Context, cli *api.Client, basePath, sectionKey string) ([]byte, error) {
	const pageLimit = 1000
	const maxIterations = 10_000

	var all []any
	offset := 0
	separator := "?"
	if strings.Contains(basePath, "?") {
		separator = "&"
	}

	for i := 0; i < maxIterations; i++ {
		pagedPath := fmt.Sprintf("%s%slimit=%d&offset=%d",
			basePath, separator, pageLimit, offset)
		raw, err := cli.GetRaw(ctx, pagedPath)
		if err != nil {
			// A later page is just as necessary as the first. Returning the
			// accumulated rows would make Export mark a truncated section as
			// complete, so let it omit the section and record the failure.
			return nil, fmt.Errorf("harvest %s at offset %d: %w", sectionKey, offset, err)
		}

		// Every successful page must contain a real array. Invalid JSON or
		// an error-shaped HTTP 200 response must not become an empty section.
		var fields map[string]json.RawMessage
		var pageItems []any
		hasMore := false
		nextOffset := 0
		if err := json.Unmarshal(raw, &fields); err == nil && fields != nil {
			for _, key := range []string{sectionKey, strings.ReplaceAll(sectionKey, "_", "-"), "items"} {
				if value, ok := fields[key]; ok {
					if err := json.Unmarshal(value, &pageItems); err != nil || pageItems == nil {
						return nil, fmt.Errorf("harvest %s at offset %d: invalid %s array", sectionKey, offset, key)
					}
					break
				}
			}
			if pageItems == nil {
				return nil, fmt.Errorf("harvest %s at offset %d: missing item array", sectionKey, offset)
			}
			if value, ok := fields["has_more"]; ok {
				var flag *bool
				if err := json.Unmarshal(value, &flag); err != nil || flag == nil {
					return nil, fmt.Errorf("harvest %s at offset %d: invalid has_more", sectionKey, offset)
				}
				hasMore = *flag
			}
			nextOffset = offset + len(pageItems)
			if value, ok := fields["next_offset"]; ok {
				var next *int
				if err := json.Unmarshal(value, &next); err != nil || next == nil || *next < 0 {
					return nil, fmt.Errorf("harvest %s at offset %d: invalid next_offset", sectionKey, offset)
				}
				nextOffset = *next
			}
		} else {
			// Older endpoints can return a bare array without pagination.
			if err := json.Unmarshal(raw, &pageItems); err != nil || pageItems == nil {
				return nil, fmt.Errorf("harvest %s at offset %d: invalid JSON page", sectionKey, offset)
			}
		}

		all = append(all, pageItems...)
		if !hasMore {
			return json.Marshal(map[string]any{sectionKey: all, "count": len(all)})
		}
		if nextOffset <= offset || len(pageItems) == 0 {
			return nil, fmt.Errorf("harvest %s at offset %d: pagination did not advance", sectionKey, offset)
		}
		offset = nextOffset
	}

	return nil, fmt.Errorf("harvest %s: exceeded %d pages before completion", sectionKey, maxIterations)
}

// InspectResult is the structured output of Inspect — what's in a backup
// without applying it. Safe to call without admin role on the *target*
// server (it never touches the network); only the encrypting admin creds
// are needed to decrypt.
type InspectResult struct {
	// Path is the source file path.
	Path string `json:"path"`
	// FileSize is the encrypted .fpconfig size in bytes.
	FileSize int64 `json:"file_size"`
	// FormatVersion read from the file header (NOT from manifest.json).
	FormatVersion uint8 `json:"format_version"`
	// Manifest is the raw manifest.json payload as a map.
	Manifest map[string]any `json:"manifest"`
	// StackFiles lists files/* entries with their decompressed size.
	StackFiles []InspectFile `json:"stack_files"`
	// ConfigBundle reports only the complete-server bundle's presence and size.
	// Its contents include credentials and must never appear in inspect output.
	ConfigBundle *InspectFile `json:"config_bundle,omitempty"`
	// Warnings reports export failures recorded in an otherwise valid archive.
	// No warnings does not establish completeness for legacy manifests that
	// do not declare which contents were captured.
	Warnings []string `json:"warnings,omitempty"`
	// Sections lists api/* sections with their item counts.
	Sections []InspectSection `json:"sections"`
	// TotalItems is the sum of Sections[].Count.
	TotalItems int `json:"total_items"`
	// Coverage is the series ↔ mappings cross-reference: how many series
	// are missing a mapping, broken down by source_type so the user can
	// distinguish "expected" no-mapping series (calculated, manual,
	// simulated, _system telemetry) from "external" orphans that should
	// probably be cleaned up. Empty if either series.json or mappings.json
	// is missing/empty.
	Coverage Coverage `json:"coverage"`
}

type InspectFile struct {
	Name string `json:"name"` // e.g. "compose.yml"
	Size int64  `json:"size"` // uncompressed bytes
}

type InspectSection struct {
	Name  string `json:"name"`  // e.g. "users"
	Count int    `json:"count"` // number of items
	Bytes int64  `json:"bytes"` // uncompressed bytes
}

// Coverage breaks down how series relate to mappings: which series have
// at least one mapping feeding them, which legitimately don't (calculated,
// manual, simulated, _system telemetry), and which are external-source
// orphans that should probably be cleaned up.
//
// Series:mapping is N:1 (many mappings can feed one series for redundancy),
// so MappingsCount can exceed SeriesWithMapping. Likewise SeriesCount can
// exceed MappedSeriesCount because non-external series don't need mappings.
type Coverage struct {
	SeriesCount       int      `json:"series_count"`
	MappingsCount     int      `json:"mappings_count"`
	SeriesWithMapping int      `json:"series_with_mapping"` // distinct series paths referenced by ≥1 mapping
	SeriesNoMapping   int      `json:"series_no_mapping"`   // series with zero mappings
	SystemTelemetry   int      `json:"system_telemetry"`    // _system.*  (no mapping expected)
	SourceCalculated  int      `json:"source_calculated"`   // source_type=calculated (no mapping expected)
	SourceManual      int      `json:"source_manual"`       // source_type=manual (no mapping expected)
	SourceSimulated   int      `json:"source_simulated"`    // source_type=simulated (no mapping expected)
	ExternalOrphans   int      `json:"external_orphans"`    // source_type=external AND no mapping → cleanup candidates
	OrphanExamples    []string `json:"orphan_examples"`     // up to 10 example paths
	RedundantMappings int      `json:"redundant_mappings"`  // total mappings - distinct mapped series (excess due to N:1 redundancy)
}

// inspectDeclaredContents checks only claims made by the manifest. Older
// writers omitted these fields, and optional services need not have stores.
// Reading a promised entry also verifies its ZIP checksum; listing its size
// alone would make a damaged entry appear usable.
func inspectDeclaredContents(manifest map[string]any, entries map[string]*zip.File) ([]string, error) {
	var warnings []string
	if incomplete, _ := manifest["incomplete"].(bool); incomplete {
		warnings = append(warnings, "Export was marked INCOMPLETE in the manifest")
	}
	if problems, ok := manifest["errors"].([]any); ok {
		for _, problem := range problems {
			if message, ok := problem.(string); ok && message != "" {
				warnings = append(warnings, "Export: "+message)
			}
		}
	}

	var expected, problems []string
	if value, present := manifest["bundle"]; present && value != nil {
		if bundle, ok := value.(bool); !ok {
			problems = append(problems, "manifest bundle is not a boolean")
		} else if bundle {
			expected = append(expected, "api/config-bundle.json")
		}
	}
	for _, field := range []string{"sections", "config_stores"} {
		value, present := manifest[field]
		if !present || value == nil {
			continue
		}
		names, ok := value.([]any)
		if !ok {
			problems = append(problems, "manifest "+field+" is not an array")
			continue
		}
		for _, value := range names {
			name, ok := value.(string)
			if !ok || name == "" {
				problems = append(problems, "manifest "+field+" contains an invalid entry name")
				continue
			}
			if field == "config_stores" {
				expected = append(expected, "files/"+strings.ReplaceAll(name, "/", "_"))
			} else {
				if name == "asset_types" {
					name = "asset-types"
				}
				expected = append(expected, "api/"+name+".json")
			}
		}
	}
	if value, present := manifest["database_schemas"]; present && value != nil {
		names, ok := value.([]any)
		if !ok {
			problems = append(problems, "manifest database_schemas is not an array")
		} else {
			for _, v := range names {
				name, _ := v.(string)
				if _, known := databackup.KnownServiceSchema(name); !known {
					problems = append(problems, "manifest database_schemas contains an invalid schema name")
				}
			}
			if len(names) > 0 {
				expected = append(expected, "files/"+databackup.ConfigSchemasEntry)
			}
		}
	}
	for _, name := range expected {
		f, ok := entries[name]
		if !ok {
			problems = append(problems, "missing declared entry "+name)
			continue
		}
		if _, err := readZipFile(f); err != nil {
			problems = append(problems, fmt.Sprintf("unreadable declared entry %s: %v", name, err))
		}
	}
	if len(problems) > 0 {
		return warnings, fmt.Errorf("backup contents do not match manifest: %s", strings.Join(problems, "; "))
	}
	return warnings, nil
}

// extractStringField pulls a string from a JSON object, returning "" if
// the field is missing or not a string. Survives raw types from
// json.Unmarshal into interface{}.
func extractStringField(item any, key string) string {
	obj, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	v, ok := obj[key].(string)
	if !ok {
		return ""
	}
	return v
}

// assetPathOf returns the asset-path portion of a series path
// ("name@asset.path" → "asset.path"). Returns the whole string if there
// is no @.
func assetPathOf(seriesPath string) string {
	at := strings.IndexByte(seriesPath, '@')
	if at < 0 {
		return seriesPath
	}
	return seriesPath[at+1:]
}

// isSystemSeries returns true if a series is internal telemetry that the
// server writes directly (no mapping expected). System series live under
// the `_system.*` asset path.
func isSystemSeries(seriesPath string) bool {
	ap := assetPathOf(seriesPath)
	return ap == "_system" || strings.HasPrefix(ap, "_system.") || strings.HasPrefix(ap, "_system/")
}

// computeCoverage builds the coverage report by cross-referencing the
// series and mappings arrays from a parsed backup. seriesItems and
// mappingsItems are the []any payloads extracted from api/series.json
// and api/mappings.json respectively (after extractItems).
func computeCoverage(seriesItems, mappingsItems []any) Coverage {
	cov := Coverage{
		SeriesCount:   len(seriesItems),
		MappingsCount: len(mappingsItems),
	}

	// Build the set of series paths that have ≥1 mapping. We deduplicate
	// because N:1 redundancy lets two mappings reference the same series.
	mapped := make(map[string]struct{}, len(mappingsItems))
	for _, m := range mappingsItems {
		ts := extractStringField(m, "target_series")
		if ts != "" {
			mapped[ts] = struct{}{}
		}
	}
	cov.SeriesWithMapping = len(mapped)
	cov.RedundantMappings = cov.MappingsCount - cov.SeriesWithMapping
	if cov.RedundantMappings < 0 {
		cov.RedundantMappings = 0 // safety: shouldn't go negative
	}

	// Bucket every series.
	for _, s := range seriesItems {
		path := extractStringField(s, "path")
		if path == "" {
			continue
		}
		if _, hasMap := mapped[path]; hasMap {
			continue
		}
		cov.SeriesNoMapping++

		if isSystemSeries(path) {
			cov.SystemTelemetry++
			continue
		}
		switch extractStringField(s, "source_type") {
		case "calculated":
			cov.SourceCalculated++
		case "manual":
			cov.SourceManual++
		case "simulated":
			cov.SourceSimulated++
		case "external", "":
			// "" means the API didn't include source_type; treat as
			// external since that's the implicit default and the most
			// common case where a missing mapping is a real problem.
			cov.ExternalOrphans++
			if len(cov.OrphanExamples) < 10 {
				cov.OrphanExamples = append(cov.OrphanExamples, path)
			}
		default:
			// Unrecognized source_type (future enum value) — count as
			// orphan so it gets surfaced rather than hidden.
			cov.ExternalOrphans++
			if len(cov.OrphanExamples) < 10 {
				cov.OrphanExamples = append(cov.OrphanExamples, path)
			}
		}
	}
	return cov
}

// Inspect decrypts a .fpconfig file with the supplied admin credentials,
// parses the payload zip, and returns a structured summary of its contents.
// Performs no API calls and writes nothing to disk — safe to run against
// a backup without a Core server present.
func Inspect(path, user, pass string) (InspectResult, error) {
	res := InspectResult{Path: path}

	enc, err := os.ReadFile(path)
	if err != nil {
		return res, err
	}
	res.FileSize = int64(len(enc))

	// The decrypt() helper already validates magic + format version.
	plain, err := decrypt(enc, user, pass)
	if err != nil {
		return res, err
	}
	// We re-extract the format version byte after the magic for the caller
	// (decrypt() consumed it but didn't return it).
	if len(enc) >= 5 {
		res.FormatVersion = enc[4]
	}

	zr, err := zip.NewReader(bytes.NewReader(plain), int64(len(plain)))
	if err != nil {
		return res, fmt.Errorf("invalid archive inside backup: %w", err)
	}

	// Index entries by name for selective reads.
	entries := map[string]*zip.File{}
	for _, f := range zr.File {
		entries[f.Name] = f
	}

	// Manifest
	if f, ok := entries["manifest.json"]; ok {
		raw, err := readZipFile(f)
		if err != nil {
			return res, fmt.Errorf("unreadable manifest.json: %w", err)
		}
		if err := json.Unmarshal(raw, &res.Manifest); err != nil {
			return res, fmt.Errorf("invalid manifest.json: %w", err)
		}
		if res.Manifest == nil {
			return res, errors.New("invalid manifest.json: expected a JSON object")
		}
	}
	res.Warnings, err = inspectDeclaredContents(res.Manifest, entries)
	if err != nil {
		return res, err
	}

	// Stack files (files/*)
	stackNames := []string{"compose.yml", ".env", "gateway.yaml", "engine-seccomp.json"}
	for _, store := range databackup.ConfigStores(databackup.Env{}) {
		stackNames = append(stackNames, strings.ReplaceAll(store.Rel, "/", "_"))
	}
	stackNames = append(stackNames, databackup.ConfigSchemasEntry)
	for _, name := range stackNames {
		f, ok := entries["files/"+name]
		if !ok {
			continue
		}
		res.StackFiles = append(res.StackFiles, InspectFile{
			Name: name,
			Size: int64(f.UncompressedSize64),
		})
	}
	if f, ok := entries["api/config-bundle.json"]; ok {
		res.ConfigBundle = &InspectFile{Name: "config-bundle.json", Size: int64(f.UncompressedSize64)}
	}

	// API sections (api/*). The order here mirrors the import dependency
	// order so the inspect output reads top-to-bottom in the same order
	// the items would be applied. We also retain series + mappings arrays
	// for the coverage cross-reference below.
	var seriesItems, mappingsItems []any
	for _, sec := range []struct{ name, key, file string }{
		{"roles", "roles", "roles.json"},
		{"asset-types", "asset_types", "asset-types.json"},
		{"users", "users", "users.json"},
		{"datasources", "datasources", "datasources.json"},
		{"assets", "assets", "assets.json"},
		{"series", "series", "series.json"},
		{"mappings", "mappings", "mappings.json"},
		{"relationships", "relationships", "relationships.json"},
		{"annotations", "annotations", "annotations.json"},
	} {
		f, ok := entries["api/"+sec.file]
		if !ok {
			continue
		}
		raw, err := readZipFile(f)
		if err != nil {
			continue
		}
		items := extractItems(raw, sec.key)
		res.Sections = append(res.Sections, InspectSection{
			Name:  sec.name,
			Count: len(items),
			Bytes: int64(f.UncompressedSize64),
		})
		res.TotalItems += len(items)
		switch sec.name {
		case "series":
			seriesItems = items
		case "mappings":
			mappingsItems = items
		}
	}

	// Cross-reference series ↔ mappings. Skipped when either side is
	// empty (e.g. a backup of an asset-types-only test instance).
	if len(seriesItems) > 0 || len(mappingsItems) > 0 {
		res.Coverage = computeCoverage(seriesItems, mappingsItems)
	}

	return res, nil
}

// HumanReadable formats an InspectResult for terminal display.
func (r InspectResult) HumanReadable() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Backup file: %s\n", r.Path)
	fmt.Fprintf(&b, "  File size:       %s\n", humanBytes(r.FileSize))
	fmt.Fprintf(&b, "  Format version:  %d\n", r.FormatVersion)
	if r.Manifest != nil {
		if v, ok := r.Manifest["falconpulsar_version"].(string); ok {
			fmt.Fprintf(&b, "  FalconPulsar:    %s\n", v)
		}
		if v, ok := r.Manifest["exported_at"].(string); ok {
			fmt.Fprintf(&b, "  Exported:        %s\n", v)
		}
		if v, ok := r.Manifest["source_host"].(string); ok {
			fmt.Fprintf(&b, "  Source host:     %s\n", v)
		}
		if v, ok := r.Manifest["source_platform"].(string); ok {
			fmt.Fprintf(&b, "  Source platform: %s\n", v)
		}
	}
	if len(r.Warnings) > 0 {
		fmt.Fprintf(&b, "\nWarnings:\n")
		for _, warning := range r.Warnings {
			fmt.Fprintf(&b, "  ! %s\n", warning)
		}
	}
	if r.ConfigBundle != nil {
		fmt.Fprintf(&b, "\nComplete-server config bundle: present (%s)\n", humanBytes(r.ConfigBundle.Size))
	} else {
		fmt.Fprintf(&b, "\nComplete-server config bundle: absent\n")
	}
	if len(r.StackFiles) > 0 {
		fmt.Fprintf(&b, "\nStack files:\n")
		for _, f := range r.StackFiles {
			fmt.Fprintf(&b, "  • %-15s %s\n", f.Name, humanBytes(f.Size))
		}
	}
	if len(r.Sections) > 0 {
		fmt.Fprintf(&b, "\nAPI sections:\n")
		for _, s := range r.Sections {
			fmt.Fprintf(&b, "  • %-14s %5d items  (%s)\n",
				s.Name, s.Count, humanBytes(s.Bytes))
		}
		fmt.Fprintf(&b, "\nTotal: %d items across %d sections\n",
			r.TotalItems, len(r.Sections))
	}
	if r.Coverage.SeriesCount > 0 || r.Coverage.MappingsCount > 0 {
		c := r.Coverage
		fmt.Fprintf(&b, "\nCoverage (series ↔ mappings):\n")
		fmt.Fprintf(&b, "  • series with mapping:     %5d  (%s)\n",
			c.SeriesWithMapping, pctOf(c.SeriesWithMapping, c.SeriesCount))
		fmt.Fprintf(&b, "  • series without mapping:  %5d  (%s)\n",
			c.SeriesNoMapping, pctOf(c.SeriesNoMapping, c.SeriesCount))
		if c.SeriesNoMapping > 0 {
			// Indented breakdown by why a series has no mapping.
			rows := []struct {
				label string
				count int
				note  string
			}{
				{"_system telemetry", c.SystemTelemetry, "(internal — no mapping expected)"},
				{"source=calculated", c.SourceCalculated, "(derived from FPQ — no mapping expected)"},
				{"source=manual", c.SourceManual, "(user-entered — no mapping expected)"},
				{"source=simulated", c.SourceSimulated, "(twin output — no mapping expected)"},
				{"source=external (ORPHANS)", c.ExternalOrphans,
					"← cleanup candidates"},
			}
			for _, row := range rows {
				if row.count > 0 {
					fmt.Fprintf(&b, "      ├─ %-28s %5d  %s\n",
						row.label, row.count, row.note)
				}
			}
			if len(c.OrphanExamples) > 0 {
				fmt.Fprintf(&b, "      └─ example orphans:\n")
				for _, p := range c.OrphanExamples {
					fmt.Fprintf(&b, "            %s\n", p)
				}
			}
		}
		if c.RedundantMappings > 0 {
			fmt.Fprintf(&b,
				"  • redundant mappings:     %5d  (mappings beyond 1-per-series, e.g. N:1 failover)\n",
				c.RedundantMappings)
		}
	}
	return b.String()
}

// pctOf renders an X/Y count as "X (P%)" with safe div-by-zero handling.
func pctOf(part, total int) string {
	if total <= 0 {
		return "0%"
	}
	return fmt.Sprintf("%.1f%%", 100.0*float64(part)/float64(total))
}

func humanBytes(n int64) string {
	const k = 1024
	switch {
	case n < k:
		return fmt.Sprintf("%d B", n)
	case n < k*k:
		return fmt.Sprintf("%.1f KiB", float64(n)/k)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(k*k))
	}
}

// extractItems normalises the JSON returned by a list endpoint into a flat
// array of objects. The Core API uses several response shapes depending on
// the endpoint:
//
//	[{...}, {...}]                  ← raw array (rare)
//	{"items": [...]}                ← generic wrapper
//	{"users": [...]}                ← keyed by entity type (most common)
//	{"series": [...], "total": ...} ← keyed + paginated
//
// `sectionKey` is the entity name (e.g. "users") used to try a keyed lookup.
func extractItems(raw []byte, sectionKey string) []any {
	// Try a bare array first.
	var arr []any
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	// Try the keyed-by-section convention first ("users" → users[])
	if v, ok := obj[sectionKey].([]any); ok {
		return v
	}
	// Try generic "items" wrapper
	if v, ok := obj["items"].([]any); ok {
		return v
	}
	// Try a few aliases (hyphen vs underscore vs singular)
	for _, alias := range []string{
		strings.ReplaceAll(sectionKey, "-", "_"),
		strings.TrimSuffix(sectionKey, "s"),
	} {
		if v, ok := obj[alias].([]any); ok {
			return v
		}
	}
	return nil
}

// stripServerIDs removes fields the target server should generate fresh.
// Without this, the POST would either fail with a uniqueness conflict or
// clone the source instance's UUIDs into the target (collision risk).
//
// We strip top-level `id`, `created_at`, `updated_at`, and `disk_bytes`
// (a runtime stat). The natural keys (`name`, `path`, `username`) are kept
// so the server can de-dupe.
// orderAssetsParentsFirst sorts assets so every asset is preceded by its
// ancestors, using the hierarchy path rather than the id.
//
// Ordering by id does not work: Core returns assets in sorted BYTE order over
// "_asset/id/<decimal>", so "100" sorts before "95". Ordering by path DEPTH
// does, because a parent's path is always a proper prefix of its children's and
// therefore strictly shallower. Ties keep their original relative order so the
// result is deterministic.
//
// Assets with no usable path keep their position relative to each other and go
// last, since nothing can be known about their placement.
func orderAssetsParentsFirst(items []any) []any {
	depth := func(v any) (int, bool) {
		obj, ok := v.(map[string]any)
		if !ok {
			return 0, false
		}
		p, ok := obj["path"].(string)
		if !ok || p == "" {
			return 0, false
		}
		return strings.Count(strings.Trim(p, "/"), "/"), true
	}

	withPath := make([]any, 0, len(items))
	withoutPath := make([]any, 0)
	for _, it := range items {
		if _, ok := depth(it); ok {
			withPath = append(withPath, it)
		} else {
			withoutPath = append(withoutPath, it)
		}
	}

	sort.SliceStable(withPath, func(i, j int) bool {
		di, _ := depth(withPath[i])
		dj, _ := depth(withPath[j])
		return di < dj
	})

	return append(withPath, withoutPath...)
}

// secretMask is what Core substitutes for password / token / client_key /
// private_key on the public datasource endpoints (FP_SECRET_MASK in
// rest_common.h). It must never be written back as if it were a credential.
const secretMask = "********"

// secretConfigKeys mirrors SECRET_CONFIG_KEYS in falconpulsar-core's
// rest_common.c. Keep the two in step.
var secretConfigKeys = []string{"password", "token", "client_key", "private_key"}

// stripMaskedSecrets removes config keys whose value is the mask, so a create
// never persists "********" as a real credential. Keys holding a genuine value
// are left alone — a backup taken from a Core old enough to return unmasked
// configs still restores directly.
func stripMaskedSecrets(item any) any {
	obj, ok := item.(map[string]any)
	if !ok {
		return item
	}
	cfg, ok := obj["config"].(map[string]any)
	if !ok {
		return obj
	}
	for _, k := range secretConfigKeys {
		if s, isStr := cfg[k].(string); isStr && s == secretMask {
			delete(cfg, k)
		}
	}
	return obj
}

// restoreDatasourceSecrets writes the real credentials over the datasources the
// create pass just made from the masked public export. The values come from
// GET /api/v1/admin/config-bundle, the admin-only channel that already carries
// password hashes and MFA secrets; the archive as a whole is encrypted.
//
// Matched by NAME, not id: the target mints its own ids.
func restoreDatasourceSecrets(ctx context.Context, cli *api.Client, bundleRaw []byte,
	summary *ImportSummary) {

	if len(bundleRaw) == 0 {
		return
	}
	var bundle struct {
		DatasourceSecrets []struct {
			Name   string         `json:"name"`
			Config map[string]any `json:"config"`
		} `json:"datasource_secrets"`
	}
	if err := json.Unmarshal(bundleRaw, &bundle); err != nil || len(bundle.DatasourceSecrets) == 0 {
		// A v1/v2 archive, or one taken from a Core that predates the section.
		// Nothing to apply; the datasources keep whatever the create stored.
		return
	}

	// Resolve name -> id on the target.
	idByName := map[string]uint64{}
	if raw, err := cli.GetRaw(ctx, "/api/v1/datasources"); err == nil {
		for _, it := range extractItems(raw, "datasources") {
			if o, ok := it.(map[string]any); ok {
				name, _ := o["name"].(string)
				if id, ok := o["id"].(float64); ok && name != "" {
					idByName[name] = uint64(id)
				}
			}
		}
	}

	st := summary.Sections["datasource-secrets"]
	for _, ds := range bundle.DatasourceSecrets {
		id, found := idByName[ds.Name]
		if !found {
			// The datasource itself failed to import; its secret has nowhere
			// to go. Already counted as an error in the datasources section.
			continue
		}
		// Never write the mask, even from the bundle.
		for _, k := range secretConfigKeys {
			if s, isStr := ds.Config[k].(string); isStr && s == secretMask {
				delete(ds.Config, k)
			}
		}
		path := fmt.Sprintf("/api/v1/datasources/%d", id)
		if _, err := cli.PatchJSON(ctx, path, map[string]any{"config": ds.Config}); err != nil {
			st.Errors++
			summary.TotalErrors++
			st.ErrorDetails = appendCapped(st.ErrorDetails, ds.Name+": "+err.Error(), 5)
			continue
		}
		st.Created++
	}
	if st.Created > 0 || st.Errors > 0 {
		summary.Sections["datasource-secrets"] = st
	}
}

func stripServerIDs(item any) any {
	obj, ok := item.(map[string]any)
	if !ok {
		return item
	}
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		switch k {
		case "id", "created_at", "updated_at", "disk_bytes",
			"point_count", "first_timestamp", "last_timestamp",
			"last_value_ts", "last_value":
			// drop
		default:
			out[k] = v
		}
	}
	return out
}

// userForCreate prepares a user from users.json for POST /api/v1/users, which
// is only used when the backup's complete bundle (the part with the password
// hashes) is missing or was refused. The list never carries a password, and
// Core refuses an account without one, so until now every user failed here.
//
// The account gets a random password that is shown and stored nowhere, and is
// marked to change it. That keeps the name, e-mail address and full name, and
// leaves an account nobody can sign in to until an administrator sets a new
// password. A known or shared default would be an open door instead.
func userForCreate(item any) any {
	obj, ok := item.(map[string]any)
	if !ok {
		return item
	}
	out := make(map[string]any, len(obj)+2)
	for k, v := range obj {
		out[k] = v
	}
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		// No password: Core refuses the account, which is the safe outcome.
		delete(out, "password")
		return out
	}
	out["password"] = base64.RawURLEncoding.EncodeToString(secret)
	out["must_change_password"] = true
	return out
}

// ensureSeriesAsset guarantees a series import item carries the "asset" field
// (the asset PATH) that POST /api/v1/series requires to place the series.
// GET /api/v1/series emits the full series "path" ("name@asset.path") and a
// numeric "asset_id", but never a bare "asset" — so on import we derive it
// from the path. No-op if "asset" is already present or the path has no "@".
func ensureSeriesAsset(item any) any {
	obj, ok := item.(map[string]any)
	if !ok {
		return item
	}
	if a, ok := obj["asset"].(string); ok && a != "" {
		return item // already present
	}
	path, _ := obj["path"].(string)
	if path == "" {
		return item // nothing to derive from
	}
	ap := assetPathOf(path)
	if ap == "" || ap == path {
		return item // no "@" → can't split out an asset path
	}
	obj["asset"] = ap
	return obj
}

// importSeriesBulk restores series via POST /api/v1/series/bulk. Unlike the
// per-item POST /api/v1/series (which requires an "asset" field the export
// never emits AND ignores engineering limits + alarm thresholds), the bulk
// endpoint resolves the asset by path and applies the full engineering config,
// so series come back ready to use — definition + limits + alarm setpoints.
// Batched under the server's 5000-item cap; per-item status is
// created / exists / error.
func importSeriesBulk(ctx context.Context, cli *api.Client, items []any, st *SectionStats, summary *ImportSummary) {
	const batchSize = 1000
	for start := 0; start < len(items); start += batchSize {
		end := start + batchSize
		if end > len(items) {
			end = len(items)
		}
		arr := make([]any, 0, end-start)
		for _, item := range items[start:end] {
			arr = append(arr, ensureSeriesAsset(stripServerIDs(item)))
		}
		raw, err := cli.PostJSON(ctx, "/api/v1/series/bulk", map[string]any{"series": arr})
		if err != nil {
			st.Errors += len(arr)
			summary.TotalErrors += len(arr)
			st.ErrorDetails = appendCapped(st.ErrorDetails, "series/bulk: "+err.Error(), 5)
			continue
		}
		var resp struct {
			Results []struct {
				Status string `json:"status"`
				Error  string `json:"error"`
			} `json:"results"`
		}
		if json.Unmarshal(raw, &resp) != nil || len(resp.Results) != len(arr) {
			// HTTP 200 alone does not establish that any series was restored.
			st.Errors += len(arr)
			summary.TotalErrors += len(arr)
			st.ErrorDetails = appendCapped(st.ErrorDetails, "series/bulk: malformed or incomplete result; could not verify restored series", 5)
			continue
		}
		for _, r := range resp.Results {
			switch r.Status {
			case "created":
				st.Created++
				summary.TotalCreated++
			case "exists":
				st.Skipped++
				summary.TotalSkipped++
			default:
				st.Errors++
				summary.TotalErrors++
				if r.Error != "" {
					st.ErrorDetails = appendCapped(st.ErrorDetails, r.Error, 5)
				} else {
					st.ErrorDetails = appendCapped(st.ErrorDetails, "series/bulk: unexpected result status "+r.Status, 5)
				}
			}
		}
	}
}

func appendCapped(s []string, msg string, max int) []string {
	if len(s) >= max {
		return s
	}
	return append(s, msg)
}

func writeZipFile(zw *zip.Writer, name string, data []byte) error {
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func readZipFile(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// machineSpecificEnvKeys are .env keys whose values are tied to the HOST the
// stack runs on — absolute host paths and the host uid/gid — not to the
// logical configuration. On restore they must keep the TARGET host's values,
// never the backup's, or a cross-host restore repoints core's bind mount at a
// path that doesn't exist and the container crash-loops (see the capture in
// Restore). Everything else in .env (secrets, ports, feature flags, admin
// user) is portable and is correctly carried from the backup.
var machineSpecificEnvKeys = []string{
	// FP_HOME is the install directory itself, written as an absolute host path
	// by both installers. compose.yml mounts ${FP_HOME}/nginx.conf into the ui
	// and ${FP_HOME}/auth-policy.json into copilot, so carrying the backup's
	// value to a host that installed somewhere else points both bind mounts at
	// a path that does not exist — and Docker answers a missing bind source by
	// CREATING a root-owned directory where a file belongs. Restoring onto a
	// different install path left the stack unable to start.
	"FP_HOME",
	"FP_DATA_DIR",
	"FP_GATEWAY_DATA_DIR",
	"FP_ENGINE_DATA_DIR",
	"FP_COPILOT_DATA_DIR",
	"FP_GATEWAY_CONFIG",
	"FP_UID",
	"FP_GID",
	// The database's passwords. A configuration restore does not touch the
	// database or restart it, and the running database still expects the
	// target's passwords (it takes new ones only on its next start). Carrying
	// the backup's would lock the services out until then.
	"FP_PG_ADMIN_PASSWORD",
	"FP_PG_GATEWAY_PASSWORD",
	"FP_PG_ENGINE_PASSWORD",
	"FP_PG_COPILOT_PASSWORD",
	"FP_PG_VIEWER_PASSWORD",
}

// keepIfMissingEnvKeys are portable secrets the backup's .env normally carries
// (its value wins), but that an older backup may predate. When the restored
// .env lacks one, the target's value is kept instead of leaving it unset.
// FP_MCP_TOKEN pairs the outside assistant service with ai-gateway; both read
// it from this one .env, so any value works as long as it is not empty.
var keepIfMissingEnvKeys = []string{
	"FP_MCP_TOKEN",
}

// readEnvValues returns the values of the given keys found in a KEY=VALUE
// .env file. Comment and blank lines are skipped; keys absent from the file
// are simply omitted from the returned map. Never errors (missing file -> {}).
func readEnvValues(path string, keys []string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		eq := strings.IndexByte(trimmed, '=')
		if eq <= 0 {
			continue
		}
		if key := trimmed[:eq]; want[key] {
			out[key] = trimmed[eq+1:]
		}
	}
	return out
}

// sanitizeRestoredEnv fixes up a restored .env in place:
//  1. rewrites any FP_AI_GATEWAY_ENABLED line to =true (a legacy-compat
//     artifact from pre-mandatory-gateway installs that nothing may set false);
//  2. re-applies the target host's machine-specific keys (preserved) over
//     whatever the backup carried, so a backup from another host cannot
//     repoint this host's data dirs / uid-gid.
//
// No-op when the file is absent. `preserved` is the map captured from the
// target's .env before the backup overwrote it (may be empty).
func sanitizeRestoredEnv(path string, preserved map[string]string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(string(data), "\n")
	changed := false

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "FP_AI_GATEWAY_ENABLED=") &&
			trimmed != "FP_AI_GATEWAY_ENABLED=true" {
			lines[i] = "FP_AI_GATEWAY_ENABLED=true"
			changed = true
		}
	}

	// Re-apply preserved host-specific values: overwrite the key in place
	// where present, append it when the backup's .env lacked it entirely.
	for _, key := range machineSpecificEnvKeys {
		val, ok := preserved[key]
		if !ok {
			continue // target had no value to preserve — leave the backup's
		}
		newLine := key + "=" + val
		found := false
		for i, line := range lines {
			if strings.HasPrefix(strings.TrimSpace(line), key+"=") {
				if lines[i] != newLine {
					lines[i] = newLine
					changed = true
				}
				found = true
				break
			}
		}
		if !found {
			lines = append(lines, newLine)
			changed = true
		}
	}

	// Portable secrets the backup predates: append the target's value only
	// when the restored .env has no non-empty line for the key.
	for _, key := range keepIfMissingEnvKeys {
		val := preserved[key]
		if val == "" {
			continue
		}
		present, emptyAt := false, -1
		for i, line := range lines {
			t := strings.TrimSpace(line)
			if !strings.HasPrefix(t, key+"=") {
				continue
			}
			if t == key+"=" {
				emptyAt = i
				continue
			}
			present = true
			break
		}
		switch {
		case present:
		case emptyAt >= 0:
			lines[emptyAt] = key + "=" + val
			changed = true
		default:
			lines = append(lines, key+"="+val)
			changed = true
		}
	}

	if changed {
		_ = os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0600)
	}
}

func extractTo(f *zip.File, dst string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, rc)
	return err
}

func hostname() string {
	if h, err := os.Hostname(); err == nil {
		return h
	}
	return "unknown"
}

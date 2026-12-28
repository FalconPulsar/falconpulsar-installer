// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

// The move of the services' records from SQLite files into the database.
//
// Each service makes the copy itself, the first time it starts on an image
// that keeps its record in the database, and renames its file to
// <name>.migrated-<UTC time>. What is here is what an update needs around
// that: which files there are, what the database already holds, and putting
// the files back under their own names when the update fails.
//
// The installer's upgrade has the same rules for the first two
// (shared/lib/existing.sh, "fp_backup_before_database_move" and the functions
// after it): keep them in step. It does not put files back.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// LegacyStore is one SQLite file a service copies into the database.
type LegacyStore struct {
	Service string // "gateway", "engine" or "copilot"
	Path    string // on the host
}

// gatewayLegacyStores are the AI Gateway's files, in both of its schemas.
var gatewayLegacyStores = []string{
	"ai_config.db", "confirm_ids.db", "conversations.db", "knowledge.db", "outside.db",
	"proposals.db", "ssr.db", "user_memory.db", "watches.db",
}

// LegacyStores lists every file a service copies into the database, whether
// it exists or not.
func LegacyStores(e Env) []LegacyStore {
	var out []LegacyStore
	if e.GatewayDir != "" {
		for _, name := range gatewayLegacyStores {
			out = append(out, LegacyStore{"gateway", filepath.Join(e.GatewayDir, name)})
		}
	}
	if e.EngineDir != "" {
		out = append(out, LegacyStore{"engine", filepath.Join(e.EngineDir, "db", "fp-agentics.db")})
	}
	if e.CopilotDir != "" {
		out = append(out, LegacyStore{"copilot", filepath.Join(e.CopilotDir, "command-center.db")})
	}
	return out
}

// PresentLegacyStores are those of LegacyStores that are there under their
// own names: the files a service still has to copy.
func PresentLegacyStores(e Env) []LegacyStore {
	var out []LegacyStore
	for _, s := range LegacyStores(e) {
		if fileExists(s.Path) {
			out = append(out, s)
		}
	}
	return out
}

// DatabaseCopies is what the database already holds of the services' records.
type DatabaseCopies struct {
	EngineTables  int             // tables of the Engine's schema with a row
	CopilotTables int             // the same for Command Center
	GatewayFiles  map[string]bool // names of the files the AI Gateway copied
}

// The rule is each service's own: the Engine and Command Center copy only
// into a record with no row in it, and the Gateway keeps the names of the
// files it copied. query_to_xml with tableforest off: an empty table must
// give no element, not an error.
var databaseCopiesSQL = []string{
	`select 'engine|'||count(*) from pg_tables t where schemaname='engine' and (xpath('//c/text()', query_to_xml(format('select 1 as c from %I.%I limit 1', schemaname, tablename), false, false, '')))[1] is not null`,
	`select 'copilot|'||count(*) from pg_tables t where schemaname='copilot' and (xpath('//c/text()', query_to_xml(format('select 1 as c from %I.%I limit 1', schemaname, tablename), false, false, '')))[1] is not null`,
	`select 'gateway|'||x::text from pg_tables t, unnest(xpath('//name/text()', query_to_xml(format('select name from %I.%I', schemaname, tablename), false, false, ''))) x where tablename='fp_imported_files' and schemaname in ('gateway','gateway_history')`,
}

// ReadDatabaseCopies asks the running database which services already have a
// record in it. An error means the database could not be asked.
func ReadDatabaseCopies(ctx context.Context, e Env) (DatabaseCopies, error) {
	e.postgresDefaults()
	out, err := e.psql(ctx, postgresDB, databaseCopiesSQL...)
	if err != nil {
		return DatabaseCopies{}, err
	}
	return parseDatabaseCopies(out), nil
}

func parseDatabaseCopies(out string) DatabaseCopies {
	c := DatabaseCopies{GatewayFiles: map[string]bool{}}
	for _, line := range strings.Split(out, "\n") {
		kind, value, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok {
			continue
		}
		switch kind {
		case "engine":
			c.EngineTables, _ = strconv.Atoi(value)
		case "copilot":
			c.CopilotTables, _ = strconv.Atoi(value)
		case "gateway":
			c.GatewayFiles[value] = true
		}
	}
	return c
}

// AlreadyCopied returns the files, of those given, whose service already has
// its record in the database. Such a file would be left unread: the service
// uses the record in the database.
func (c DatabaseCopies) AlreadyCopied(stores []LegacyStore) []LegacyStore {
	var out []LegacyStore
	for _, s := range stores {
		switch s.Service {
		case "engine":
			if c.EngineTables > 0 {
				out = append(out, s)
			}
		case "copilot":
			if c.CopilotTables > 0 {
				out = append(out, s)
			}
		case "gateway":
			if c.GatewayFiles[filepath.Base(s.Path)] {
				out = append(out, s)
			}
		}
	}
	return out
}

// MoveStampLayout is the UTC time a service writes into the name of a file
// it has copied: store.db.migrated-20261204T124033Z.
const MoveStampLayout = "20060102T150405Z"

// RestoreLegacyStoreFiles puts back, under its own name, each file a service
// renamed at or after since (written as MoveStampLayout), with the journal
// that was renamed beside it. A file that is there under its own name is
// never replaced. Returns how many files it put back.
func RestoreLegacyStoreFiles(e Env, since string) int {
	count := 0
	for _, s := range LegacyStores(e) {
		if pathExists(s.Path) {
			continue
		}
		kept, _ := filepath.Glob(s.Path + ".migrated-*")
		for _, k := range kept {
			if !fileExists(k) {
				continue
			}
			rest := strings.TrimPrefix(k, s.Path+".migrated-")
			stamp, suffix := rest, ""
			if i := strings.Index(rest, "-"); i >= 0 {
				stamp, suffix = rest[:i], rest[i:]
			}
			// Same length and letters: comparing the text compares the times.
			if len(stamp) != len(since) || stamp < since {
				continue
			}
			if pathExists(s.Path + suffix) {
				continue
			}
			if os.Rename(k, s.Path+suffix) == nil {
				count++
			}
		}
	}
	return count
}

// serviceOfStore maps a LegacyStore's service to its compose service and to
// the schemas that hold its record.
var serviceOfStore = map[string]struct {
	Compose string
	Schemas []string
}{
	"gateway": {"ai-gateway", []string{"gateway", GatewayHistorySchema}},
	"engine":  {"ai-engine", []string{"engine"}},
	"copilot": {"copilot", []string{"copilot"}},
}

// ComposeServicesOf names the compose services that own the given files.
func ComposeServicesOf(stores []LegacyStore) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range stores {
		if svc, ok := serviceOfStore[s.Service]; ok && !seen[svc.Compose] {
			seen[svc.Compose] = true
			out = append(out, svc.Compose)
		}
	}
	return out
}

// UseFilesAgain makes the services copy their files into the database a
// second time: for each service that owns one of the files given (those a
// second attempt found beside a record already in the database), the record
// in the database is set aside as <schema>_pre_restore_<time> and an empty
// one takes its place. Nothing is dropped. The services must be stopped.
//
// The AI Gateway keeps nine files in two schemas, and both are set aside
// together. That is refused unless every file the database says it copied is
// there under its own name: a file that is not would be left out of the new
// record without a word.
//
// Returns the names of what was set aside.
func UseFilesAgain(ctx context.Context, e Env, found []LegacyStore, copies DatabaseCopies) ([]string, error) {
	e.postgresDefaults()
	services := map[string]bool{}
	for _, s := range found {
		if _, ok := serviceOfStore[s.Service]; !ok {
			return nil, fmt.Errorf("%q is not a service whose files move into the database", s.Service)
		}
		services[s.Service] = true
	}
	if services["gateway"] {
		var missing []string
		for name := range copies.GatewayFiles {
			if !fileExists(filepath.Join(e.GatewayDir, name)) {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return nil, fmt.Errorf("the database holds the AI Gateway's copy of %s, and no file of that name is in %s: replacing the copy in the database would leave it out",
				strings.Join(missing, ", "), e.GatewayDir)
		}
	}
	var asides []string
	for _, service := range []string{"gateway", "engine", "copilot"} {
		if !services[service] {
			continue
		}
		for _, schema := range serviceOfStore[service].Schemas {
			aside, err := SetServiceSchemaAside(ctx, e, schema)
			if err != nil {
				return asides, err
			}
			if aside != "" {
				asides = append(asides, aside)
			}
		}
	}
	return asides, nil
}

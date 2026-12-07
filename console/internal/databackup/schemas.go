// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

// The services' schemas, for the CONFIGURATION backup (.fpconfig).
//
// The AI Engine and Command Center keep their records in the stack's
// database, each in a schema of its own name. A configuration backup used to
// carry them as SQLite files; it now carries one dump of those schemas,
// whole (history included: the owner's decision, 2026-12-03, because a list
// of "configuration tables" would have to be kept in three implementations).
//
// A restore never drops what is there: each schema in place is renamed to
// <schema>_pre_restore_<time> and a new one takes its name.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// ConfigSchemasEntry is the dump's name inside a configuration backup,
// under files/.
const ConfigSchemasEntry = "postgres-schemas.dump"

// ServiceSchema ties a schema to the service that owns it.
type ServiceSchema struct {
	Schema    string // also the login that owns it
	Container string // the service's container
	// LegacyStores are the SQLite files (as a configuration backup names
	// them, under files/) that held this record before it moved to the
	// database.
	LegacyStores []string
}

// ServiceSchemas lists the schemas a configuration backup carries. A schema
// with no tables is never dumped.
//
// The AI Gateway's login owns a second schema, gateway_history
// (conversations, what it remembers about each person, proposals). It is
// deliberately not here: that is history, it belongs to the data backup, and
// restoring a configuration must leave it alone.
var ServiceSchemas = []ServiceSchema{
	{Schema: "gateway", Container: "falconpulsar-ai-gateway",
		LegacyStores: []string{"ai_config.db", "ssr.db", "knowledge.db", "watches.db"}},
	{Schema: "engine", Container: "falconpulsar-ai-engine", LegacyStores: []string{"db_fp-agentics.db"}},
	{Schema: "copilot", Container: "falconpulsar-copilot", LegacyStores: []string{"command-center.db"}},
}

// GatewayHistorySchema is the AI Gateway's second schema: conversations,
// what it remembers about each person, proposals. Its login owns it. A
// configuration backup never carries it and never replaces it; the data
// backup (the whole database) does.
const GatewayHistorySchema = "gateway_history"

// gatewayHistoryStores are the SQLite files that held that record before.
var gatewayHistoryStores = []string{
	"conversations.db", "user_memory.db", "proposals.db", "confirm_ids.db", "outside.db",
}

// schemaOwner is the login that owns a schema this package may set aside.
func schemaOwner(schema string) (string, bool) {
	if schema == GatewayHistorySchema {
		return "gateway", true
	}
	if _, ok := KnownServiceSchema(schema); ok {
		return schema, true
	}
	return "", false
}

// KnownServiceSchema reports whether name is one of ServiceSchemas. Names
// read from an archive are checked with it before they reach a statement.
func KnownServiceSchema(name string) (ServiceSchema, bool) {
	for _, s := range ServiceSchemas {
		if s.Schema == name {
			return s, true
		}
	}
	return ServiceSchema{}, false
}

// PostgresRunning reports whether the database's container is running.
func PostgresRunning(ctx context.Context, e Env) bool {
	e.postgresDefaults()
	return e.ContainerRunning(ctx, postgresContainer)
}

func (e Env) schemaTables(ctx context.Context, schema string) (string, error) {
	return e.psql(ctx, postgresDB, "SELECT count(*) FROM pg_tables WHERE schemaname = '"+schema+"'")
}

// DumpServiceSchemas writes one dump (pg_dump, custom format, one snapshot)
// of every service schema that holds at least one table, and names them.
// With none, nothing is written and the list is empty.
func DumpServiceSchemas(ctx context.Context, e Env, w io.Writer) ([]string, error) {
	e.postgresDefaults()
	if !e.ContainerRunning(ctx, postgresContainer) {
		return nil, fmt.Errorf("%s is not running, so the records the AI Engine and Command Center keep in it cannot be exported", postgresContainer)
	}
	var schemas []string
	for _, s := range ServiceSchemas {
		n, err := e.schemaTables(ctx, s.Schema)
		if err != nil {
			return nil, err
		}
		if n != "" && n != "0" {
			schemas = append(schemas, s.Schema)
		}
	}
	if len(schemas) == 0 {
		return nil, nil
	}
	// The Engine's catalogue cache (names read from the customer's databases)
	// is left out: its tables are dumped, its rows are not. It is read again.
	argv := []string{"pg_dump", "--format=custom", "--dbname=" + postgresDB, "--exclude-table-data=engine.catalog_*"}
	for _, s := range schemas {
		argv = append(argv, "--schema="+s)
	}
	if err := e.DockerStream(ctx, postgresContainer, argv, nil, w); err != nil {
		return nil, fmt.Errorf("dump: %w", err)
	}
	return schemas, nil
}

// asideName returns a schema name nothing has yet.
func (e Env) asideName(ctx context.Context, schema string) (string, error) {
	base := schema + "_pre_restore_" + time.Now().UTC().Format("20060102_150405")
	name := base
	for n := 2; ; n++ {
		taken, err := e.psql(ctx, postgresDB, "SELECT 1 FROM pg_namespace WHERE nspname = '"+name+"'")
		if err != nil {
			return "", err
		}
		if taken != "1" {
			return name, nil
		}
		if n > 100 {
			return "", fmt.Errorf("no free name to set schema %s aside (tried %s … %s)", schema, base, name)
		}
		name = fmt.Sprintf("%s_%d", base, n)
	}
}

// SetServiceSchemaAside renames a service's schema out of the way and puts
// an empty one, owned by the same login, in its place. The service must be
// stopped. Returns the new name of what was set aside, or "" when the schema
// held no table (it is then left as it is: there is nothing to keep).
//
// Used on its own when a backup from before the move is restored: the
// service then finds an empty record beside its restored SQLite file, and
// copies the file in on its next start.
func SetServiceSchemaAside(ctx context.Context, e Env, schema string) (string, error) {
	e.postgresDefaults()
	owner, ok := schemaOwner(schema)
	if !ok {
		return "", fmt.Errorf("%q is not a service schema", schema)
	}
	n, err := e.schemaTables(ctx, schema)
	if err != nil {
		return "", err
	}
	exists, err := e.psql(ctx, postgresDB, "SELECT 1 FROM pg_namespace WHERE nspname = '"+schema+"'")
	if err != nil {
		return "", err
	}
	if exists == "1" && (n == "" || n == "0") {
		return "", nil
	}
	if exists != "1" {
		_, err := e.psql(ctx, postgresDB, "CREATE SCHEMA "+schema+" AUTHORIZATION "+owner)
		return "", err
	}
	aside, err := e.asideName(ctx, schema)
	if err != nil {
		return "", err
	}
	// One -c, so one transaction: the name is never without a schema.
	if _, err := e.psql(ctx, postgresDB,
		"ALTER SCHEMA "+schema+" RENAME TO "+aside+"; CREATE SCHEMA "+schema+" AUTHORIZATION "+owner); err != nil {
		return "", fmt.Errorf("setting schema %s aside: %w", schema, err)
	}
	return aside, nil
}

// RestoreServiceSchemas loads the named schemas from a dump made by
// DumpServiceSchemas. The services that own them must be stopped.
//
// Each schema in place is set aside first. Only objects inside the named
// schemas are taken from the dump, whatever else it holds, and all of it in
// one transaction. If the load fails, the new schemas are dropped and the
// ones set aside get their names back. Returns what was set aside.
func RestoreServiceSchemas(ctx context.Context, e Env, dump io.Reader, schemas []string) ([]string, error) {
	e.postgresDefaults()
	if len(schemas) == 0 {
		return nil, nil
	}
	for _, s := range schemas {
		if _, ok := KnownServiceSchema(s); !ok {
			return nil, fmt.Errorf("the backup names a schema this installer does not restore: %q", s)
		}
	}
	if !e.ContainerRunning(ctx, postgresContainer) {
		return nil, fmt.Errorf("%s is not running: the records in the backup cannot be restored", postgresContainer)
	}

	asides := map[string]string{}
	undo := func() error {
		back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		var firstErr error
		for _, s := range schemas {
			stmt := "DROP SCHEMA IF EXISTS " + s + " CASCADE"
			if a := asides[s]; a != "" {
				stmt += "; ALTER SCHEMA " + a + " RENAME TO " + s
			} else {
				stmt += "; CREATE SCHEMA " + s + " AUTHORIZATION " + s
			}
			if _, err := e.psql(back, postgresDB, stmt); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
	for _, s := range schemas {
		a, err := SetServiceSchemaAside(ctx, e, s)
		if err != nil {
			if uerr := undo(); uerr != nil {
				return nil, fmt.Errorf("%v; and what was set aside could not be put back (%v)", err, uerr)
			}
			return nil, err
		}
		asides[s] = a
	}

	// --no-privileges: the dump carries the grants of the read-only viewer
	// login, and a database without that login (an installation from before
	// it) would refuse them and, with --exit-on-error, the whole restore. The
	// tables' owners come from the dump; the database gives the viewer its
	// grants again as each table is created.
	argv := []string{"pg_restore", "--exit-on-error", "--single-transaction", "--no-privileges", "--dbname=" + postgresDB}
	for _, s := range schemas {
		argv = append(argv, "--schema="+s)
	}
	if loadErr := e.DockerStream(ctx, postgresContainer, argv, dump, io.Discard); loadErr != nil {
		if uerr := undo(); uerr != nil {
			return nil, fmt.Errorf("loading the records failed (%v), and the previous ones could not be put back (%v): they are still in the database under a _pre_restore_ name", loadErr, uerr)
		}
		return nil, fmt.Errorf("loading the records failed; the previous ones are back in place: %w", loadErr)
	}
	var out []string
	for _, s := range schemas {
		if a := asides[s]; a != "" {
			out = append(out, fmt.Sprintf("schema %s in database %s (drop it with: docker exec %s psql -d %s -c 'DROP SCHEMA %s CASCADE')",
				a, postgresDB, postgresContainer, postgresDB, a))
		}
	}
	return out, nil
}

// dockerCLI runs `docker <args…>`; replaceable in tests.
var dockerCLI = func(ctx context.Context, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %v — %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// StopServices stops the running containers among names and returns the
// ones it stopped, for StartServices. A service that reads its record while
// the schema under it is replaced would go on with what it holds in memory,
// and one that writes would put rows into the new record before its own
// start has looked at it.
func StopServices(ctx context.Context, e Env, names []string) ([]string, error) {
	e.postgresDefaults()
	var stopped []string
	for _, n := range names {
		if !e.ContainerRunning(ctx, n) {
			continue
		}
		if err := dockerCLI(ctx, "stop", "-t", "30", n); err != nil {
			return stopped, err
		}
		stopped = append(stopped, n)
	}
	return stopped, nil
}

// StartServices starts containers StopServices stopped.
func StartServices(ctx context.Context, names []string) error {
	var firstErr error
	for _, n := range names {
		if err := dockerCLI(ctx, "start", n); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// LegacyRecordsRestored names the service schemas whose record an archive
// just put back as a SQLite file (restored lists the services restored;
// e supplies their directories). Those services would not read the file
// while their schema in the database holds rows.
func LegacyRecordsRestored(e Env, restored map[string]bool) []string {
	var out []string
	if restored["gateway"] {
		// The Gateway refuses to start on a file whose tables already hold
		// rows in the database, so each of its two schemas makes room for
		// the files that belong to it.
		for _, s := range ServiceSchemas {
			if s.Schema != "gateway" {
				continue
			}
			for _, f := range s.LegacyStores {
				if fileExists(e.GatewayDir + "/" + f) {
					out = append(out, "gateway")
					break
				}
			}
		}
		for _, f := range gatewayHistoryStores {
			if fileExists(e.GatewayDir + "/" + f) {
				out = append(out, GatewayHistorySchema)
				break
			}
		}
	}
	if restored["engine"] && fileExists(e.EngineDir+"/db/fp-agentics.db") {
		out = append(out, "engine")
	}
	if restored["copilot"] && fileExists(e.CopilotDir+"/command-center.db") {
		out = append(out, "copilot")
	}
	return out
}

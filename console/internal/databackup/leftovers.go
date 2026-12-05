// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

// What a restore, a rollback or the move into the database leaves behind in
// the database itself: a database or a schema renamed
// <name>_pre_restore_<UTC time>. Nothing here is ever dropped by the code
// that set it aside; `fp cleanup` lists these and drops the ones its operator
// chooses.

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// AsideInDatabase is one database or schema that was set aside.
type AsideInDatabase struct {
	// Kind is "database" or "schema".
	Kind string
	Name string
	// Bytes is the size on disk, as the database reports it.
	Bytes int64
	// SetAsideAt is the time in the name.
	SetAsideAt time.Time
}

// The only names this package ever gives to what it sets aside. A name is
// checked against these before it reaches a statement, and again before a
// drop: nothing else can be dropped through here.
var (
	asideDatabaseName = regexp.MustCompile(`^falconpulsar_pre_restore_(\d{8}_\d{6})(_\d{1,3})?$`)
	asideSchemaName   = regexp.MustCompile(`^(gateway|gateway_history|engine|copilot)_pre_restore_(\d{8}_\d{6})(_\d{1,3})?$`)
)

func asideTime(stamp string) time.Time {
	t, _ := time.ParseInLocation("20060102_150405", stamp, time.UTC)
	return t
}

// AsidesInDatabase lists the databases and schemas that were set aside. The
// database's container must be running.
func AsidesInDatabase(ctx context.Context, e Env) ([]AsideInDatabase, error) {
	e.postgresDefaults()
	if !e.ContainerRunning(ctx, postgresContainer) {
		return nil, fmt.Errorf("%s is not running", postgresContainer)
	}
	var out []AsideInDatabase
	rows, err := e.psql(ctx, "postgres",
		`SELECT datname || '|' || pg_database_size(datname) FROM pg_database WHERE datname LIKE 'falconpulsar\_pre\_restore\_%' ORDER BY datname`)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(rows, "\n") {
		name, size, ok := strings.Cut(strings.TrimSpace(line), "|")
		m := asideDatabaseName.FindStringSubmatch(name)
		if !ok || m == nil {
			continue
		}
		n, _ := strconv.ParseInt(size, 10, 64)
		out = append(out, AsideInDatabase{Kind: "database", Name: name, Bytes: n, SetAsideAt: asideTime(m[1])})
	}
	rows, err = e.psql(ctx, postgresDB,
		`SELECT n.nspname || '|' || coalesce((SELECT sum(pg_total_relation_size(c.oid)) FROM pg_class c WHERE c.relnamespace = n.oid AND c.relkind IN ('r','m')), 0)
		   FROM pg_namespace n WHERE n.nspname LIKE '%\_pre\_restore\_%' ORDER BY n.nspname`)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(rows, "\n") {
		name, size, ok := strings.Cut(strings.TrimSpace(line), "|")
		m := asideSchemaName.FindStringSubmatch(name)
		if !ok || m == nil {
			continue
		}
		n, _ := strconv.ParseInt(size, 10, 64)
		out = append(out, AsideInDatabase{Kind: "schema", Name: name, Bytes: n, SetAsideAt: asideTime(m[2])})
	}
	return out, nil
}

// DropAsideInDatabase drops one database or schema that was set aside. It
// refuses any name that is not one this package gives to what it sets aside.
func DropAsideInDatabase(ctx context.Context, e Env, a AsideInDatabase) error {
	e.postgresDefaults()
	switch a.Kind {
	case "database":
		if !asideDatabaseName.MatchString(a.Name) {
			return fmt.Errorf("%q is not a database that was set aside", a.Name)
		}
		_, err := e.psql(ctx, "postgres", "DROP DATABASE "+a.Name)
		return err
	case "schema":
		if !asideSchemaName.MatchString(a.Name) {
			return fmt.Errorf("%q is not a schema that was set aside", a.Name)
		}
		_, err := e.psql(ctx, postgresDB, "DROP SCHEMA "+a.Name+" CASCADE")
		return err
	}
	return fmt.Errorf("unknown kind %q", a.Kind)
}

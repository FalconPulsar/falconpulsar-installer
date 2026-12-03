// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

// The stack's SQL and vector database (compose profile "postgres").
//
// Its data is in a Docker volume, not a host directory, so it is not copied
// as files. A backup asks the running database for a dump (pg_dump, custom
// format: one consistent snapshot, taken while the services keep working)
// and stores it as one archive entry. A restore loads that dump into a NEW
// database and only then takes the old one's place; the old one is renamed,
// never dropped, like every other thing a restore replaces.
//
// Logins are not in the dump. The image creates them from the passwords in
// .env on every start, so they exist before a restore begins.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	postgresService   = "postgres"
	postgresContainer = "falconpulsar-postgres"
	postgresDB        = "falconpulsar"
	postgresArcPath   = "postgres/falconpulsar.dump"
	postgresSemantics = "point-in-time (pg_dump, one snapshot)"
)

// ErrPostgresNotRunning: the database is switched on but its container is
// not running, so there is nothing to ask for a dump. The backup is refused
// rather than written without the database.
var ErrPostgresNotRunning = errors.New(
	"the database is switched on (\"postgres\" in COMPOSE_PROFILES) but " + postgresContainer +
		" is not running, so it cannot be backed up; start the stack (fp start) and run the backup again")

// ErrNoPostgresInArchive: the archive holds no database dump.
var ErrNoPostgresInArchive = errors.New("this archive holds no database dump")

// profileListHas reports whether a COMPOSE_PROFILES value names profile.
func profileListHas(list, profile string) bool {
	for _, p := range strings.Split(list, ",") {
		if strings.EqualFold(strings.Trim(strings.TrimSpace(p), `"' `), profile) {
			return true
		}
	}
	return false
}

func realDockerStream(ctx context.Context, container string, argv []string, stdin io.Reader, stdout io.Writer) error {
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(append(args, container), argv...)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker exec %s %s: %v — %s", container, argv[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (e *Env) postgresDefaults() {
	if e.ContainerRunning == nil {
		e.ContainerRunning = realContainerRunning
	}
	if e.DockerStream == nil {
		e.DockerStream = realDockerStream
	}
}

// psql runs statements as the database's administrator, on the socket inside
// the container (no password), against database db. Each statement is its
// own transaction; the first failure stops the rest.
func (e Env) psql(ctx context.Context, db string, statements ...string) (string, error) {
	argv := []string{"psql", "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-d", db}
	for _, s := range statements {
		argv = append(argv, "-c", s)
	}
	var out bytes.Buffer
	err := e.DockerStream(ctx, postgresContainer, argv, nil, &out)
	return strings.TrimSpace(out.String()), err
}

// backupPostgres adds the database's dump to the archive. The dump is first
// written to a temporary file in stageDir (the archive's own directory),
// because a tar entry needs its size before its content.
//
// Returns false, nil when there is no database on this install.
func backupPostgres(ctx context.Context, e Env, tw *tar.Writer, stageDir string) (bool, error) {
	e.postgresDefaults()
	if !e.ContainerRunning(ctx, postgresContainer) {
		if e.PostgresEnabled {
			return false, ErrPostgresNotRunning
		}
		return false, nil
	}
	tmp, err := os.CreateTemp(stageDir, ".fp-pgdump-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	// --compress=0: the archive is gzipped as a whole; compressing twice
	// only costs time.
	if err := e.DockerStream(ctx, postgresContainer,
		[]string{"pg_dump", "--format=custom", "--compress=0", "--dbname=" + postgresDB}, nil, tmp); err != nil {
		return false, fmt.Errorf("dump: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := addFile(tw, tmp.Name(), postgresArcPath); err != nil {
		return false, err
	}
	return true, nil
}

// WaitPostgresHealthy waits until the database's container reports healthy.
func WaitPostgresHealthy(ctx context.Context, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.State.Health.Status}}", postgresContainer).Output()
		if err == nil && strings.TrimSpace(string(out)) == "healthy" {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(time.Second)
	}
}

// RestorePostgres loads the archive's database dump. The database's
// container must be running and the services that use it stopped.
//
// The database in place is first closed to new connections and renamed to
// falconpulsar_pre_restore_<time>; the dump is then loaded into a new
// database of the original name. If loading fails, the partial database is
// dropped and the old one is put back, open, under its own name. On success
// the returned string names what was set aside (empty when there was no
// database before); it stays closed to connections until an operator drops
// it.
func RestorePostgres(ctx context.Context, e Env, archive string) (string, error) {
	e.postgresDefaults()

	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	tr := tar.NewReader(gz)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if h.Name == postgresArcPath && h.Typeflag == tar.TypeReg {
			found = true
			break
		}
	}
	if !found {
		return "", ErrNoPostgresInArchive
	}
	if !e.ContainerRunning(ctx, postgresContainer) {
		return "", fmt.Errorf("%s is not running: the database cannot be restored", postgresContainer)
	}

	exists, err := e.psql(ctx, "postgres", "SELECT 1 FROM pg_database WHERE datname = '"+postgresDB+"'")
	if err != nil {
		return "", err
	}
	aside := ""
	if exists == "1" {
		// A name no database has yet (two restores can fall in one second).
		base := postgresDB + "_pre_restore_" + time.Now().UTC().Format("20060102_150405")
		aside = base
		for n := 2; ; n++ {
			taken, err := e.psql(ctx, "postgres", "SELECT 1 FROM pg_database WHERE datname = '"+aside+"'")
			if err != nil {
				return "", err
			}
			if taken != "1" {
				break
			}
			if n > 100 {
				return "", fmt.Errorf("no free name for the database to set aside (tried %s … %s)", base, aside)
			}
			aside = fmt.Sprintf("%s_%d", base, n)
		}
		if _, err := e.psql(ctx, "postgres",
			"ALTER DATABASE "+postgresDB+" ALLOW_CONNECTIONS false",
			"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '"+postgresDB+"' AND pid <> pg_backend_pid()",
			"ALTER DATABASE "+postgresDB+" RENAME TO "+aside,
		); err != nil {
			// Whatever step failed, leave the database open under its name.
			_, _ = e.psql(ctx, "postgres", "ALTER DATABASE "+postgresDB+" ALLOW_CONNECTIONS true")
			return "", fmt.Errorf("setting the current database aside: %w", err)
		}
	}

	// --create: the dump makes the database itself, with its access rules
	// and each service's settings in it, exactly as they were.
	loadErr := e.DockerStream(ctx, postgresContainer,
		[]string{"pg_restore", "--create", "--exit-on-error", "--dbname=postgres"}, tr, io.Discard)
	if loadErr == nil {
		if aside == "" {
			return "", nil
		}
		return fmt.Sprintf("database %s in %s (closed to connections; drop it with: docker exec %s dropdb %s)",
			aside, postgresContainer, postgresContainer, aside), nil
	}

	// Put things back. A cancelled context must not stop this.
	back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	undo := []string{"DROP DATABASE IF EXISTS " + postgresDB + " WITH (FORCE)"}
	if aside != "" {
		undo = append(undo,
			"ALTER DATABASE "+aside+" RENAME TO "+postgresDB,
			"ALTER DATABASE "+postgresDB+" ALLOW_CONNECTIONS true")
	}
	if _, err := e.psql(back, "postgres", undo...); err != nil {
		if aside != "" {
			return "", fmt.Errorf("loading the dump failed (%v), and the previous database could not be put back (%v): it is still there as %s",
				loadErr, err, aside)
		}
		return "", fmt.Errorf("loading the dump failed (%v), and the partial database could not be removed (%v)", loadErr, err)
	}
	if aside != "" {
		return "", fmt.Errorf("loading the dump failed; the previous database is back in place: %w", loadErr)
	}
	return "", fmt.Errorf("loading the dump failed: %w", loadErr)
}

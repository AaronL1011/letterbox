// Package db opens the node's SQLite database: the home of its projections (read models).
//
// There are two pools over one file. The writer has a single connection, because
// SQLite serializes writers anyway and this makes busy errors impossible. The readers
// are many query_only connections that see consistent WAL snapshots and never block
// the writer.
//
// Modules declare migrations at registration time and the kernel applies them on start:
//
//	//go:embed migrations/*.sql
//	var migrations embed.FS
//	k.DB.Migrations("example", migrations)
//
// A module's first migration, and any migration whose first line is "-- rebuild",
// asks for the module's read model to be replayed from the event log: the projector
// does it before going live (see projection). So a module added to a running app
// sees the events from before it, and a migration that changes what a projection
// keeps can empty its tables and have them refilled.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver: no cgo, trivial cross-compiles
)

// DB is the node-local database.
type DB struct {
	W *sql.DB // single writer connection (projector, migrations)
	R *sql.DB // read-only pool (handlers, pages)

	sets []migrationSet
}

type migrationSet struct {
	module string
	fsys   fs.FS
}

// Open prepares both pools. Like sql.Open, it doesn't touch the file until first use.
func Open(file string) (*DB, error) {
	pragmas := []string{"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(1)", "temp_store(memory)"}
	dsn := func(extra ...string) string {
		q := url.Values{}
		for _, p := range append(slices.Clone(pragmas), extra...) {
			q.Add("_pragma", p)
		}
		return "file:" + file + "?" + q.Encode()
	}
	w, err := sql.Open("sqlite", dsn()+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetConnMaxIdleTime(0)

	r, err := sql.Open("sqlite", dsn("query_only(1)"))
	if err != nil {
		return nil, errors.Join(err, w.Close())
	}
	r.SetMaxOpenConns(max(4, runtime.NumCPU()))
	return &DB{W: w, R: r}, nil
}

// Close closes both pools.
func (d *DB) Close() error { return errors.Join(d.R.Close(), d.W.Close()) }

// Migrations declares a module's migrations: files named NNNN_description.sql at the
// root of fsys (sub-directories are allowed via fs.Sub). Versions must be unique per module.
// module names the read model for rebuilds: the projector replays the log into the
// handlers registered alongside it.
func (d *DB) Migrations(module string, fsys fs.FS) {
	d.sets = append(d.sets, migrationSet{module, fsys})
}

// Modules lists the modules that have declared migrations, in order.
func (d *DB) Modules() []string {
	out := make([]string, len(d.sets))
	for i, s := range d.sets {
		out[i] = s.module
	}
	return out
}

// RebuildMarker, as the first line of a migration, asks for its module's read model
// to be replayed from the log once the migration has run.
const RebuildMarker = "-- rebuild"

// Read runs fn in a read-only transaction. Everything fn reads comes from one
// consistent snapshot. That's how a page renders together with its exact stream cursor.
func (d *DB) Read(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.R.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Write runs fn in a write transaction on the single writer connection.
func (d *DB) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

type migration struct {
	version int
	name    string
	file    string
}

// Migrate applies every pending migration. Each migration runs in its own transaction
// together with its bookkeeping row.
func (d *DB) Migrate(ctx context.Context) error {
	if _, err := d.W.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS _migrations (
		module TEXT NOT NULL, version INTEGER NOT NULL, name TEXT NOT NULL, applied_at TEXT NOT NULL,
		PRIMARY KEY (module, version))`); err != nil {
		return fmt.Errorf("db: migrations table: %w", err)
	}
	// Read models waiting to be replayed from the log, and how far each has got. A
	// row is written with the migration that asks for it, so a crash mid-replay
	// resumes rather than leaving a half-filled table.
	if _, err := d.W.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS _rebuilds (
		module TEXT PRIMARY KEY, seq INTEGER NOT NULL) STRICT`); err != nil {
		return fmt.Errorf("db: rebuilds table: %w", err)
	}
	for _, set := range d.sets {
		ms, err := list(set.fsys)
		if err != nil {
			return fmt.Errorf("db: %s migrations: %w", set.module, err)
		}
		for _, m := range ms {
			if err := d.apply(ctx, set, m); err != nil {
				return fmt.Errorf("db: %s migration %04d_%s: %w", set.module, m.version, m.name, err)
			}
		}
	}
	return nil
}

func (d *DB) apply(ctx context.Context, set migrationSet, m migration) error {
	return d.Write(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM _migrations WHERE module = ? AND version = ?`,
			set.module, m.version).Scan(&n); err != nil || n > 0 {
			return err
		}
		body, err := fs.ReadFile(set.fsys, m.file)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			return err
		}
		first, _, _ := strings.Cut(string(body), "\n")
		if m.version == 1 || strings.TrimSpace(first) == RebuildMarker {
			if _, err := tx.ExecContext(ctx, `INSERT INTO _rebuilds (module, seq) VALUES (?, 0)
				ON CONFLICT (module) DO UPDATE SET seq = 0`, set.module); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO _migrations (module, version, name, applied_at) VALUES (?, ?, ?, ?)`,
			set.module, m.version, m.name, time.Now().UTC().Format(time.RFC3339))
		return err
	})
}

func list(fsys fs.FS) ([]migration, error) {
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, err
	}
	var out []migration
	seen := map[int]string{}
	for _, f := range files {
		base := strings.TrimSuffix(path.Base(f), ".sql")
		num, name, ok := strings.Cut(base, "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil || v <= 0 {
			return nil, fmt.Errorf("%s: want NNNN_description.sql", f)
		}
		if prev, dup := seen[v]; dup {
			return nil, fmt.Errorf("%s and %s share version %d", prev, f, v)
		}
		seen[v] = f
		out = append(out, migration{version: v, name: name, file: f})
	}
	slices.SortFunc(out, func(a, b migration) int { return a.version - b.version })
	return out, nil
}

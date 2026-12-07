// Package store is legion's database: one Turso file, <home>/legion.db,
// holding the structured records (projects, items with their runs, checks
// and decisions) and embeddings of them. What agents and the sandbox work
// on stays in files under <home>/items/<id>: specs, check files, logs and
// worktrees.
//
// Turso locks the file to one process. While legion serve runs it holds the
// lock, and the CLI reaches the records through the server instead; Open
// reports that case as ErrLocked.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "turso.tech/database/tursogo"
)

// ErrLocked means another process, normally legion serve, has the database.
var ErrLocked = errors.New("the database is open in another legion process")

type Store struct {
	DB   *sql.DB
	Home string
}

// Path is the database file in home.
func Path(home string) string { return filepath.Join(home, "legion.db") }

// Open opens home's database, creating it and its schema as needed.
func Open(home string) (*Store, error) {
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, err
	}
	libraryCacheOnce.Do(libraryCache)
	db, err := sql.Open("turso", Path(home)+"?_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db, Home: home}
	if err := s.migrate(); err != nil {
		db.Close()
		if locked(err) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

var libraryCacheOnce sync.Once

// libraryCache makes sure tursogo can read the cache it unpacks its native
// library into. By default that is under the user's cache directory, which
// malachi's sandbox hides: legion's own tests, run there by the gate or by
// an agent building legion, would fail to load the library. Where that
// directory cannot be read or made, the temp directory serves instead.
// TURSO_GO_CACHE_DIR, when set, is left alone.
func libraryCache() {
	if os.Getenv("TURSO_GO_CACHE_DIR") != "" {
		return
	}
	if d, err := os.UserCacheDir(); err == nil {
		dir := filepath.Join(d, "turso-go")
		if err := os.MkdirAll(dir, 0o755); err == nil {
			if _, err := os.ReadDir(dir); err == nil {
				return
			}
		}
	}
	os.Setenv("TURSO_GO_CACHE_DIR", os.TempDir())
}

func locked(err error) bool {
	m := err.Error()
	return strings.Contains(m, "Locking error") || strings.Contains(m, "locked by another process")
}

// schema is applied in order; a database records how far it has got.
var schema = []string{
	`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	`CREATE TABLE projects (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		repo TEXT NOT NULL UNIQUE,
		syntax TEXT NOT NULL DEFAULT '',
		gate TEXT NOT NULL DEFAULT '',
		links TEXT NOT NULL DEFAULT '[]', -- JSON array
		created TEXT NOT NULL,
		updated TEXT NOT NULL
	)`,
	`CREATE TABLE items (
		id TEXT PRIMARY KEY,
		project TEXT NOT NULL DEFAULT '',
		repo TEXT NOT NULL,
		base TEXT NOT NULL DEFAULT '',
		branch TEXT NOT NULL,
		request TEXT NOT NULL,
		state TEXT NOT NULL,
		created TEXT NOT NULL,
		updated TEXT NOT NULL,
		error TEXT NOT NULL DEFAULT '',
		feedback TEXT NOT NULL DEFAULT '',
		spec_attempts INTEGER NOT NULL DEFAULT 0,
		spec_problem TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX items_project ON items (project)`,
	`CREATE TABLE runs (
		item TEXT NOT NULL,
		seq INTEGER NOT NULL,
		agent TEXT NOT NULL,
		round INTEGER NOT NULL,
		model TEXT NOT NULL DEFAULT '',
		thinking TEXT NOT NULL DEFAULT '',
		started TEXT NOT NULL,
		ended TEXT NOT NULL,
		usage TEXT NOT NULL DEFAULT '{}', -- JSON, malachi's agent.Usage
		cost REAL NOT NULL DEFAULT 0,
		cost_known INTEGER NOT NULL DEFAULT 0,
		turns INTEGER NOT NULL DEFAULT 0,
		session TEXT NOT NULL DEFAULT '',
		log TEXT NOT NULL DEFAULT '',
		outcome TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (item, seq)
	)`,
	`CREATE TABLE checks (
		item TEXT NOT NULL,
		seq INTEGER NOT NULL,
		kind TEXT NOT NULL DEFAULT '',
		label TEXT NOT NULL,
		command TEXT NOT NULL DEFAULT '',
		at TEXT NOT NULL,
		exit_code INTEGER NOT NULL,
		passed INTEGER NOT NULL,
		output TEXT NOT NULL DEFAULT '',
		tampered TEXT NOT NULL DEFAULT '[]', -- JSON array
		PRIMARY KEY (item, seq)
	)`,
	`CREATE TABLE decisions (
		item TEXT NOT NULL,
		seq INTEGER NOT NULL,
		checkpoint TEXT NOT NULL,
		round INTEGER NOT NULL,
		decision TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		override INTEGER NOT NULL DEFAULT 0,
		at TEXT NOT NULL,
		PRIMARY KEY (item, seq)
	)`,
	// One vector per (kind, ref, model): a model's vectors are compared only
	// with each other, so dimensions may differ between models.
	`CREATE TABLE embeddings (
		kind TEXT NOT NULL,   -- what was embedded, e.g. request, spec
		ref TEXT NOT NULL,    -- the item id
		model TEXT NOT NULL,  -- malachi model reference
		dims INTEGER NOT NULL,
		vec BLOB NOT NULL,    -- vector32
		text_hash TEXT NOT NULL DEFAULT '', -- of the embedded text, to skip unchanged
		created TEXT NOT NULL,
		PRIMARY KEY (kind, ref, model)
	)`,
	`CREATE INDEX embeddings_model ON embeddings (model, kind)`,
	// Agent settings edited in the UI: overrides of the registry's built-in
	// definitions. '' (or NULL tools, 0 max_cost) keeps the default.
	`CREATE TABLE agents (
		name TEXT PRIMARY KEY,
		tier TEXT NOT NULL DEFAULT '',
		model TEXT NOT NULL DEFAULT '',
		thinking TEXT NOT NULL DEFAULT '',
		tools TEXT,                -- JSON array; NULL is the default set
		max_cost REAL NOT NULL DEFAULT 0,
		role TEXT NOT NULL DEFAULT '',
		updated TEXT NOT NULL
	)`,
	// Every role prompt a run used, by its sha256, so runs record exactly
	// how their agent was set up without repeating the text.
	`CREATE TABLE role_texts (hash TEXT PRIMARY KEY, text TEXT NOT NULL)`,
	`ALTER TABLE runs ADD COLUMN tier TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE runs ADD COLUMN tools TEXT NOT NULL DEFAULT '[]'`,
	`ALTER TABLE runs ADD COLUMN max_cost REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE runs ADD COLUMN role TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE agents ADD COLUMN questions TEXT`, // JSON; NULL is the default set
	// A project's overrides of the global agent settings. NULL inherits;
	// a value, even '' (model: no pin), overrides.
	`CREATE TABLE project_agents (
		project TEXT NOT NULL,
		name TEXT NOT NULL,
		tier TEXT,
		model TEXT,
		thinking TEXT,
		tools TEXT,     -- JSON array
		max_cost REAL,
		role TEXT,
		questions TEXT, -- JSON
		updated TEXT NOT NULL,
		PRIMARY KEY (project, name)
	)`,
	// A project's models for tiers, over config.json's.
	`CREATE TABLE project_tiers (
		project TEXT NOT NULL,
		tier TEXT NOT NULL,
		model TEXT NOT NULL,
		updated TEXT NOT NULL,
		PRIMARY KEY (project, tier)
	)`,
	`ALTER TABLE runs ADD COLUMN cost_source TEXT NOT NULL DEFAULT ''`,
	// The pipeline's state machine: the item's build round, and every move
	// it made. Items from before it get their round from pipeline.Migrate.
	`ALTER TABLE items ADD COLUMN round INTEGER NOT NULL DEFAULT 0`,
	`CREATE TABLE transitions (
		item TEXT NOT NULL,
		seq INTEGER NOT NULL,
		from_state TEXT NOT NULL,
		to_state TEXT NOT NULL,
		event TEXT NOT NULL,
		round INTEGER NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		at TEXT NOT NULL,
		PRIMARY KEY (item, seq)
	)`,
	// The project's latest preflight result, JSON; '' means none has run.
	`ALTER TABLE projects ADD COLUMN preflight TEXT NOT NULL DEFAULT ''`,
}

// PutRole stores a role prompt's text under its hash, once.
func (s *Store) PutRole(hash, text string) error {
	_, err := s.DB.Exec(`INSERT INTO role_texts (hash, text) VALUES (?, ?) ON CONFLICT (hash) DO NOTHING`, hash, text)
	return err
}

// Role returns the role prompt stored under hash.
func (s *Store) Role(hash string) (string, error) {
	var t string
	err := s.DB.QueryRow(`SELECT text FROM role_texts WHERE hash = ?`, hash).Scan(&t)
	return t, err
}

func (s *Store) migrate() error {
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS schema_version (n INTEGER NOT NULL)`); err != nil {
		return err
	}
	var n int
	err := s.DB.QueryRow(`SELECT n FROM schema_version`).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.DB.Exec(`INSERT INTO schema_version VALUES (0)`); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if n > len(schema) {
		return fmt.Errorf("%s is from a newer legion (schema %d; this one knows %d)", Path(s.Home), n, len(schema))
	}
	for ; n < len(schema); n++ {
		err := s.Tx(func(tx *sql.Tx) error {
			if _, err := tx.Exec(schema[n]); err != nil {
				return fmt.Errorf("schema step %d: %w", n+1, err)
			}
			_, err := tx.Exec(`UPDATE schema_version SET n = ?`, n+1)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Tx runs f in a transaction, committing if it returns nil.
func (s *Store) Tx(f func(*sql.Tx) error) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Meta reads a value from the meta table; "" if unset.
func (s *Store) Meta(key string) (string, error) {
	var v string
	err := s.DB.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetMeta(key, value string) error {
	_, err := s.DB.Exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// --- times ----------------------------------------------------------------

// Time formats t for a TEXT column: sortable, and lossless for Go's
// time.Time (zone offset included).
func Time(t time.Time) string { return t.Format(time.RFC3339Nano) }

// ParseTime reads a Time column; "" is the zero time.
func ParseTime(s string) (time.Time, error) {
	if s == "" || s == Time(time.Time{}) {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, s)
}

// Package store keeps settings, credentials and logs in SQLite. Requests are
// served from an in-memory snapshot, so a database fault never stops them.
package store

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db      *sql.DB
	Box     *Box
	mu      sync.Mutex // one change at a time
	cur     atomic.Pointer[Config]
	secrets atomic.Pointer[map[string]string]
	subs    []func(*Config)
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value BLOB NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS config (version INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, body BLOB NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS secrets (id TEXT PRIMARY KEY, body BLOB NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS audit (id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL, detail TEXT NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS state (key TEXT PRIMARY KEY, at INTEGER NOT NULL, body BLOB NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS replies (id TEXT PRIMARY KEY, key_id TEXT NOT NULL, at INTEGER NOT NULL, expires INTEGER NOT NULL, body BLOB NOT NULL) STRICT;
CREATE INDEX IF NOT EXISTS replies_expires ON replies (expires);
CREATE TABLE IF NOT EXISTS requests (
  id TEXT PRIMARY KEY, at INTEGER NOT NULL, key_id TEXT NOT NULL, model TEXT NOT NULL, api TEXT NOT NULL,
  session TEXT NOT NULL, agent TEXT NOT NULL, parent TEXT NOT NULL, client TEXT NOT NULL,
  member TEXT NOT NULL, status INTEGER NOT NULL, class TEXT NOT NULL, stop TEXT NOT NULL,
  duration_ms INTEGER NOT NULL, first_token_ms INTEGER NOT NULL,
  input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, output INTEGER NOT NULL, reasoning INTEGER NOT NULL,
  cost REAL NOT NULL, tries INTEGER NOT NULL, flags TEXT NOT NULL, detail BLOB NOT NULL) STRICT;
CREATE INDEX IF NOT EXISTS requests_at ON requests (at);
CREATE INDEX IF NOT EXISTS requests_session ON requests (session, at);
CREATE INDEX IF NOT EXISTS requests_key ON requests (key_id, at);
CREATE TABLE IF NOT EXISTS prompts (request_id TEXT PRIMARY KEY, at INTEGER NOT NULL, body BLOB NOT NULL) STRICT;
CREATE INDEX IF NOT EXISTS prompts_at ON prompts (at);
CREATE TABLE IF NOT EXISTS videos (
  id TEXT PRIMARY KEY, key_id TEXT NOT NULL, once TEXT NOT NULL, print TEXT NOT NULL,
  at INTEGER NOT NULL, ended INTEGER NOT NULL, deleted INTEGER NOT NULL, body BLOB NOT NULL) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS videos_once ON videos (key_id, once) WHERE once<>'';
CREATE INDEX IF NOT EXISTS videos_key ON videos (key_id, at);
CREATE INDEX IF NOT EXISTS videos_running ON videos (at) WHERE ended=0;
`

// ErrWrongKey means the data was written with a different master key.
var ErrWrongKey = errors.New("the master key does not match this database: restore the original key file, or start with an empty data folder")

func Open(dir string, master []byte) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	box, err := NewBox(master)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "derby2.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	s := &Store{db: db, Box: box}
	if err := s.load(); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return s, nil
}

func (s *Store) load() error {
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("preparing the database: %w", err)
	}
	const probe = "derby2"
	var sealed []byte
	switch err := s.db.QueryRow(`SELECT value FROM meta WHERE key='key_check'`).Scan(&sealed); {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := s.db.Exec(`INSERT INTO meta VALUES ('key_check', ?)`, s.Box.Seal("key_check", []byte(probe))); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if got, err := s.Box.Open("key_check", sealed); err != nil || string(got) != probe {
			return ErrWrongKey
		}
	}

	cfg := Default()
	var body []byte
	if err := s.db.QueryRow(`SELECT body FROM config ORDER BY version DESC LIMIT 1`).Scan(&body); err == nil {
		if err := json.Unmarshal(body, cfg); err != nil {
			return fmt.Errorf("reading the saved settings: %w", err)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	secrets := map[string]string{}
	rows, err := s.db.Query(`SELECT id, body FROM secrets`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var sealed []byte
		if err := rows.Scan(&id, &sealed); err != nil {
			return err
		}
		plain, err := s.Box.Open("secret "+id, sealed)
		if err != nil {
			return fmt.Errorf("the credential of endpoint %s can't be decrypted: %w", id, err)
		}
		secrets[id] = string(plain)
	}
	s.cur.Store(cfg)
	s.secrets.Store(&secrets)
	return rows.Err()
}

func (s *Store) Close() error { return s.db.Close() }

// Snapshot returns the live settings. Callers must not change them.
func (s *Store) Snapshot() *Config { return s.cur.Load() }

// Secret returns an endpoint's credential.
func (s *Store) Secret(endpointID string) string { return (*s.secrets.Load())[endpointID] }

// Secrets returns every credential, for removing them from text.
func (s *Store) Secrets() []string {
	var out []string
	for _, v := range *s.secrets.Load() {
		out = append(out, v)
	}
	return out
}

// OnChange registers a function to call after every change.
func (s *Store) OnChange(fn func(*Config)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs = append(s.subs, fn)
}

// Edit is a change being prepared.
type Edit struct {
	*Config
	secrets map[string]string
}

// Settle stores what the vectors of an embedding model look like, unless that
// is known already. It returns the reference that counts.
func (s *Store) Settle(modelID string, ref *Reference) (*Reference, error) {
	err := s.Update("router", "set the reference vectors", modelID, func(e *Edit) error {
		m := e.Model(modelID)
		if m == nil {
			return errors.New("the model is gone")
		}
		if m.Reference == nil {
			m.Reference = ref
		}
		ref = m.Reference
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ref, nil
}

// SetSecret stores an endpoint's credential with the change.
func (e *Edit) SetSecret(endpointID, plain string) {
	e.secrets[endpointID] = plain
	if x := e.Endpoint(endpointID); x != nil {
		x.Hint = ""
		if plain != "" {
			x.Hint = Hint(plain)
		}
	}
}

const keepVersions = 50

// Update applies a change to a copy, checks it, saves it and only then makes it
// live. On any error nothing changes. actor and action go to the audit log.
func (s *Store) Update(actor, action, target string, fn func(*Edit) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(s.Snapshot())
	if err != nil {
		return err
	}
	next := &Config{}
	if err := json.Unmarshal(raw, next); err != nil {
		return err
	}
	e := &Edit{Config: next, secrets: maps.Clone(*s.secrets.Load())}
	if err := fn(e); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return err
	}
	for id := range e.secrets { // credentials of removed endpoints go too
		if next.Endpoint(id) == nil || e.secrets[id] == "" {
			delete(e.secrets, id)
		}
	}
	body, err := json.Marshal(next, json.Deterministic(true))
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("saving: %w", err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO config (at, body) VALUES (?, ?)`, now, body); err == nil {
		_, err = tx.Exec(`DELETE FROM config WHERE version <= (SELECT MAX(version) FROM config) - ?`, keepVersions)
	}
	if err == nil {
		_, err = tx.Exec(`DELETE FROM secrets`)
	}
	for id, plain := range e.secrets {
		if err == nil {
			_, err = tx.Exec(`INSERT INTO secrets VALUES (?, ?)`, id, s.Box.Seal("secret "+id, []byte(plain)))
		}
	}
	if err == nil {
		_, err = tx.Exec(`INSERT INTO audit (at, actor, action, target, detail) VALUES (?, ?, ?, ?, '')`, now, actor, action, target)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("saving: %w", err)
	}
	s.cur.Store(next)
	s.secrets.Store(&e.secrets)
	for _, fn := range s.subs {
		fn(next)
	}
	return nil
}

// Audit records something that did not change the settings, such as a sign-in.
func (s *Store) Audit(actor, action, target, detail string) error {
	_, err := s.db.Exec(`INSERT INTO audit (at, actor, action, target, detail) VALUES (?, ?, ?, ?, ?)`, time.Now().UnixMilli(), actor, action, target, detail)
	return err
}

type AuditEntry struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Target string    `json:"target"`
	Detail string    `json:"detail"`
}

func (s *Store) AuditLog(limit int) ([]AuditEntry, error) {
	rows, err := s.db.Query(`SELECT at, actor, action, target, detail FROM audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&at, &e.Actor, &e.Action, &e.Target, &e.Detail); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// Meta and SetMeta keep small internal values, such as the admin password hash.
func (s *Store) Meta(key string) ([]byte, error) {
	var v []byte
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return v, err
}

func (s *Store) SetMeta(key string, v []byte) error {
	_, err := s.db.Exec(`INSERT INTO meta VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value=excluded.value`, key, v)
	return err
}

// SaveState and LoadState keep what the router has learned across restarts.
func (s *Store) SaveState(key string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO state VALUES (?, ?, ?) ON CONFLICT (key) DO UPDATE SET at=excluded.at, body=excluded.body`, key, time.Now().UnixMilli(), body)
	return err
}

func (s *Store) LoadState(key string, v any) error {
	var body []byte
	err := s.db.QueryRow(`SELECT body FROM state WHERE key=?`, key).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

// SaveReply keeps an encrypted Responses reply until it expires.
func (s *Store) SaveReply(id, keyID string, body []byte, ttl time.Duration) error {
	now := time.Now()
	_, err := s.db.Exec(`INSERT OR REPLACE INTO replies VALUES (?, ?, ?, ?, ?)`, id, keyID, now.UnixMilli(), now.Add(ttl).UnixMilli(), s.Box.Seal("reply "+id, body))
	return err
}

// Reply returns a stored reply, or nil if there is none for this key.
func (s *Store) Reply(id, keyID string) ([]byte, error) {
	var sealed []byte
	err := s.db.QueryRow(`SELECT body FROM replies WHERE id=? AND key_id=? AND expires>?`, id, keyID, time.Now().UnixMilli()).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.Box.Open("reply "+id, sealed)
}

func (s *Store) DeleteReply(id, keyID string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM replies WHERE id=? AND key_id=?`, id, keyID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Prune removes what is past its keeping time.
func (s *Store) Prune() error {
	now := time.Now()
	old := now.AddDate(0, 0, -s.Snapshot().Settings.LogDays).UnixMilli()
	_, a := s.db.Exec(`DELETE FROM replies WHERE expires<?`, now.UnixMilli())
	_, b := s.db.Exec(`DELETE FROM requests WHERE at<?`, old)
	_, c := s.db.Exec(`DELETE FROM prompts WHERE at<?`, old)
	_, d := s.db.Exec(`DELETE FROM videos WHERE ended>0 AND ended<?`, now.AddDate(0, 0, -VideoDays).UnixMilli())
	return errors.Join(a, b, c, d)
}

// DB is for the request log, which has its own queries.
func (s *Store) DB() *sql.DB { return s.db }

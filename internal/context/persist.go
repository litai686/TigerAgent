package context

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// StoredEntry is a persisted Rail 3 archive unit, optionally carrying a dense
// embedding vector for semantic recall.
type StoredEntry struct {
	Entry
	Vec []float32
}

// EntryStore persists Rail 3 archived history (text + optional vector) so
// recall survives process restarts and spans sessions. A nil store makes the
// Manager operate in-memory only; recall still works within a single session
// but is lost on restart.
type EntryStore interface {
	Save(e Entry, vec []float32)
	LoadAll(sessionID string) []StoredEntry
	// LoadAllErr is LoadAll with a failure signal: it distinguishes "the
	// archive is empty" from "the read failed". Hydration of the shared Rail 3
	// index must not treat a transient read error as an empty archive, or
	// recall stays empty for the rest of the workspace's life.
	LoadAllErr(sessionID string) ([]StoredEntry, error)
	// LoadByTurns returns the archived entries of one session whose
	// session-global #N is in turns. Order is not guaranteed; callers sort.
	// Used by range/expand recall to fetch exactly the entries a summary
	// reference points at.
	LoadByTurns(sessionID string, turns []int) []StoredEntry
	// Delete removes every archived entry for a session. It is the cascade
	// counterpart to session deletion in the main DB; best-effort at the call
	// site — a failure must never block deleting the conversation itself.
	Delete(sessionID string) error
	// PruneOrphans removes archived entries whose session_id is not in
	// validSessionIDs. It is the self-healing GC that reconciles rail3.db
	// with the main DB after any accident (crash mid-delete, manual main-DB
	// edit, etc.). An empty validSessionIDs is treated as "keep everything"
	// so a caller error can never wipe the whole table.
	PruneOrphans(validSessionIDs []string) (int64, error)
	Close() error
}

// SQLiteStore is the default EntryStore. It owns a dedicated SQLite database
// (rail3.db, beside tigerAgent.db in the same data directory) so its writes
// never contend with the main session store, which serializes on a single
// connection with a data-directory lock. Vectors are JSON-encoded; a nil or
// empty vector is stored as NULL and simply means "ngram-only recall".
type SQLiteStore struct {
	db   *sql.DB
	mu   sync.Mutex
	path string
}

const createRail3Schema = `CREATE TABLE IF NOT EXISTS rail3_entries (
	id         TEXT    NOT NULL,
	session_id TEXT    NOT NULL,
	text       TEXT    NOT NULL,
	turn       INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	embedding  TEXT,
	PRIMARY KEY (id, session_id)
);`

// NewSQLiteStore opens (creating if needed) rail3.db inside dir. An empty dir
// returns an error so the caller can fall back to an in-memory manager.
func NewSQLiteStore(dir string) (*SQLiteStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("context: empty data dir; use in-memory manager")
	}
	path := filepath.Join(dir, "rail3.db")
	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)",
		path,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("context: open rail3 db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), createRail3Schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("context: create rail3 schema: %w", err)
	}
	return &SQLiteStore{db: db, path: path}, nil
}

// Save upserts one archived entry. It is best-effort and never blocks the
// caller: a persistence failure is logged here (the EntryStore interface
// returns nothing), so a flaky disk can never break a summarization step but
// is still observable in the logs.
func (s *SQLiteStore) Save(e Entry, vec []float32) {
	var emb string
	if len(vec) > 0 {
		if b, err := json.Marshal(vec); err == nil {
			emb = string(b)
		} else {
			slog.Warn("rail3: failed to encode embedding; saving entry without vector",
				"entry", e.ID, "session", e.SessionID, "error", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(
		context.Background(),
		`INSERT INTO rail3_entries (id, session_id, text, turn, created_at, embedding)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id, session_id) DO UPDATE SET
		   text=excluded.text, turn=excluded.turn,
		   created_at=excluded.created_at, embedding=excluded.embedding`,
		e.ID, e.SessionID, e.Text, e.Turn, e.CreatedAt, emb,
	); err != nil {
		slog.Warn("rail3: failed to persist archived entry",
			"entry", e.ID, "session", e.SessionID, "error", err)
	}
}

// LoadAll returns every persisted entry for a session, in chronological
// (turn) order. An empty sessionID loads ALL sessions — used on manager start
// to re-hydrate the in-memory index; Search filters by session at query time.
// A missing or corrupt row is skipped, never fatal.
func (s *SQLiteStore) LoadAll(sessionID string) []StoredEntry {
	entries, err := s.LoadAllErr(sessionID)
	if err != nil {
		slog.Warn("rail3: failed to query archived entries", "session", sessionID, "error", err)
	}
	return entries
}

// LoadAllErr is LoadAll with the query error surfaced instead of logged, so
// the shared-index hydration can retry a transient failure instead of marking
// the index permanently empty. rows.Err (a partial read) still yields the rows
// read so far together with the error.
func (s *SQLiteStore) LoadAllErr(sessionID string) ([]StoredEntry, error) {
	var rows *sql.Rows
	var err error
	if sessionID == "" {
		rows, err = s.db.QueryContext(context.Background(),
			`SELECT id, session_id, text, turn, created_at, embedding
			 FROM rail3_entries ORDER BY turn ASC`)
	} else {
		rows, err = s.db.QueryContext(context.Background(),
			`SELECT id, session_id, text, turn, created_at, embedding
			 FROM rail3_entries WHERE session_id = ? ORDER BY turn ASC`, sessionID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]StoredEntry, 0)
	for rows.Next() {
		var e StoredEntry
		var emb sql.NullString
		if err := rows.Scan(&e.ID, &e.SessionID, &e.Text, &e.Turn, &e.CreatedAt, &emb); err != nil {
			continue
		}
		if emb.Valid && emb.String != "" {
			_ = json.Unmarshal([]byte(emb.String), &e.Vec)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}

// LoadByTurns returns the archived entries matching the given #N indices of
// one session. Rows are read in a single statement so an expand/range call
// costs one query instead of a full-table rehydrate.
func (s *SQLiteStore) LoadByTurns(sessionID string, turns []int) []StoredEntry {
	if sessionID == "" || len(turns) == 0 {
		return nil
	}
	args := make([]any, 0, len(turns)+1)
	args = append(args, sessionID)
	placeholders := make([]string, len(turns))
	for i, t := range turns {
		placeholders[i] = "?"
		args = append(args, t)
	}
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT id, session_id, text, turn, created_at, embedding
		 FROM rail3_entries WHERE session_id = ? AND turn IN (`+strings.Join(placeholders, ",")+`)
		 ORDER BY turn ASC`, args...)
	if err != nil {
		slog.Warn("rail3: failed to query archived entries by turn", "session", sessionID, "error", err)
		return nil
	}
	defer rows.Close()
	out := make([]StoredEntry, 0, len(turns))
	for rows.Next() {
		var e StoredEntry
		var emb sql.NullString
		if err := rows.Scan(&e.ID, &e.SessionID, &e.Text, &e.Turn, &e.CreatedAt, &emb); err != nil {
			continue
		}
		if emb.Valid && emb.String != "" {
			_ = json.Unmarshal([]byte(emb.String), &e.Vec)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		slog.Warn("rail3: archived entry iteration ended early", "session", sessionID, "error", err)
	}
	return out
}

// Close releases the underlying database connection.
func (s *SQLiteStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

// Delete removes every archived entry for a session. Best-effort at the call
// site: errors are returned for logging, never fatal to the conversation
// deletion that triggered the cascade.
func (s *SQLiteStore) Delete(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(context.Background(),
		`DELETE FROM rail3_entries WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("context: delete rail3 session %s: %w", sessionID, err)
	}
	return nil
}

// PruneOrphans deletes archived entries whose session_id is absent from
// validSessionIDs. It is the self-healing GC: run at startup (or periodically)
// so orphans left by any accident are reclaimed. An empty validSessionIDs
// keeps everything — a caller that passes nothing must not wipe the table.
func (s *SQLiteStore) PruneOrphans(validSessionIDs []string) (int64, error) {
	if len(validSessionIDs) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// Collect the distinct session ids present in the archive, then delete
	// per orphaned session. This keeps every statement's bind-variable count
	// tiny regardless of how many sessions exist (a NOT IN (...) expansion
	// would hit SQLite's variable limit for very large session counts).
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT DISTINCT session_id FROM rail3_entries`)
	if err != nil {
		return 0, fmt.Errorf("context: list rail3 sessions: %w", err)
	}
	stored := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		stored = append(stored, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("context: list rail3 sessions: %w", err)
	}
	rows.Close()

	valid := make(map[string]bool, len(validSessionIDs))
	for _, id := range validSessionIDs {
		valid[id] = true
	}
	var total int64
	for _, id := range stored {
		if valid[id] {
			continue
		}
		res, err := s.db.ExecContext(context.Background(),
			`DELETE FROM rail3_entries WHERE session_id = ?`, id)
		if err != nil {
			return total, fmt.Errorf("context: prune orphaned rail3 entries: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// PurgeSessionArchive deletes a session's Rail 3 archive straight from
// rail3.db. It is the cascade counterpart invoked when a conversation is
// deleted in the main DB. Best-effort: a missing data dir or unopenable store
// is not an error (there is simply nothing to purge), while a real delete
// failure is returned for logging.
func PurgeSessionArchive(dataDir, sessionID string) error {
	if dataDir == "" {
		return nil
	}
	store, err := NewSQLiteStore(dataDir)
	if err != nil {
		return err
	}
	defer store.Close() //nolint:errcheck
	return store.Delete(sessionID)
}

// Package store persists extractions in SQLite. The pure-Go driver
// (modernc.org/sqlite) is a deliberate choice: no CGO means the Docker
// image cross-compiles to arm64 and amd64 with a plain go build, which
// matters because the deploy target is a container that must run on
// Apple Silicon and on servers alike.
//
// The schema is one table. Single pages and crawls are the same thing
// at different scale — a URL, a Markdown result, maybe entities, a
// status while a crawl runs — and one row shape keeps the UI and the
// API honest: every id in the list behaves the same when viewed,
// refreshed or deleted.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Extraction is one row: what was asked, what came back.
type Extraction struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"` // "page" or "crawl"
	URL       string    `json:"url"`
	Status    string    `json:"status"` // "running", "done", "failed"
	Title     string    `json:"title"`
	MD        string    `json:"md,omitempty"`
	Entities  string    `json:"entities,omitempty"` // JSON array as stored
	Method    string    `json:"method"`
	Pages     int       `json:"pages"`
	Error     string    `json:"error,omitempty"`
	Stopped   string    `json:"stopped,omitempty"` // crawls: the human phrase for why the walk ended
	Spec      string    `json:"spec,omitempty"`    // the crawl request as received — refresh replays it
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Store wraps the database with the small query surface the server
// needs. SQLite serializes writers, so a mutex guards nothing here —
// the pool handles it — but contexts bound everything.
type Store struct {
	db *sql.DB
}

// Open creates or opens the database at path and makes sure the schema
// exists. WAL mode keeps concurrent readers (the UI polling a running
// crawl) from blocking the writer (the crawl updating progress).
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // modernc sqlite is happiest with one writer; reads queue behind it fine at this scale
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate(ctx context.Context) error {
	const q = `CREATE TABLE IF NOT EXISTS extractions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		kind TEXT NOT NULL DEFAULT 'page',
		url TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'done',
		title TEXT NOT NULL DEFAULT '',
		md TEXT NOT NULL DEFAULT '',
		entities TEXT NOT NULL DEFAULT '',
		method TEXT NOT NULL DEFAULT '',
		pages INTEGER NOT NULL DEFAULT 1,
		error TEXT NOT NULL DEFAULT '',
		stopped TEXT NOT NULL DEFAULT '',
		spec TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at TEXT NOT NULL DEFAULT (datetime('now'))
	);
	CREATE INDEX IF NOT EXISTS idx_extractions_created ON extractions(created_at DESC);`
	_, err := s.db.ExecContext(ctx, q)
	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// InsertPage stores a finished single-page extraction.
func (s *Store) InsertPage(ctx context.Context, e Extraction) (int64, error) {
	e.Kind, e.Pages = "page", 1
	return s.insert(ctx, e)
}

func (s *Store) insert(ctx context.Context, e Extraction) (int64, error) {
	if e.Status == "" {
		e.Status = "done"
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO extractions
		(kind, url, status, title, md, entities, method, pages, error, spec)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		e.Kind, e.URL, e.Status, e.Title, e.MD, e.Entities, e.Method, e.Pages, e.Error, e.Spec)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// StartCrawl inserts a running crawl row and returns its id. The spec is
// stored verbatim so a refresh can replay the original request — mode,
// entity instruction and constraints included.
func (s *Store) StartCrawl(ctx context.Context, url, spec string) (int64, error) {
	return s.insert(ctx, Extraction{Kind: "crawl", URL: url, Status: "running", Spec: spec, Pages: 0})
}

// MarkRunning flips a row back to running — the refresh path for crawls.
func (s *Store) MarkRunning(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE extractions SET status='running', error='', updated_at=datetime('now') WHERE id=?`, id)
	return err
}

// Update rewrites a row in place, preserving the id the UI is looking at.
func (s *Store) Update(ctx context.Context, id int64, e Extraction) error {
	_, err := s.db.ExecContext(ctx, `UPDATE extractions
		SET kind=?, url=?, status=?, title=?, md=?, entities=?, method=?, pages=?, error=?, stopped=?, spec=?, updated_at=datetime('now')
		WHERE id=?`,
		e.Kind, e.URL, e.Status, e.Title, e.MD, e.Entities, e.Method, e.Pages, e.Error, e.Stopped, e.Spec, id)
	return err
}

// FinishCrawl writes the crawl outcome: the result on success, the error
// text on failure, and always the stopped phrase — the answer to "why
// did my walk end here", which is a fact about the crawl, not an error.
func (s *Store) FinishCrawl(ctx context.Context, id int64, status, title, md, method, stopped string, pages int, entities json.RawMessage, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE extractions
		SET status=?, title=?, md=?, entities=?, method=?, pages=?, stopped=?, error=?, updated_at=datetime('now')
		WHERE id=?`, status, title, md, string(entities), method, pages, stopped, errMsg, id)
	return err
}

// List returns extractions newest first, without the heavy md and
// entities bodies — the list view needs the shape, not the payload.
func (s *Store) List(ctx context.Context, limit int) ([]Extraction, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, url, status, title, method, pages, error, created_at, updated_at
		FROM extractions ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Extraction
	for rows.Next() {
		var e Extraction
		var created, updated string
		if err := rows.Scan(&e.ID, &e.Kind, &e.URL, &e.Status, &e.Title, &e.Method, &e.Pages, &e.Error, &created, &updated); err != nil {
			return nil, err
		}
		e.CreatedAt = parseTime(created)
		e.UpdatedAt = parseTime(updated)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Get returns one extraction with its full bodies.
func (s *Store) Get(ctx context.Context, id int64) (Extraction, bool, error) {
	var e Extraction
	var created, updated string
	err := s.db.QueryRowContext(ctx, `SELECT id, kind, url, status, title, md, entities, method, pages, error, stopped, spec, created_at, updated_at
		FROM extractions WHERE id=?`, id).
		Scan(&e.ID, &e.Kind, &e.URL, &e.Status, &e.Title, &e.MD, &e.Entities, &e.Method, &e.Pages, &e.Error, &e.Stopped, &e.Spec, &created, &updated)
	if err == sql.ErrNoRows {
		return e, false, nil
	}
	if err != nil {
		return e, false, err
	}
	e.CreatedAt = parseTime(created)
	e.UpdatedAt = parseTime(updated)
	return e, true, nil
}

// Delete removes one extraction.
func (s *Store) Delete(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM extractions WHERE id=?`, id)
	return err
}

// DeleteURL removes every extraction for a URL — the refresh of a page
// that redirects can otherwise fork history.
func (s *Store) DeleteURL(ctx context.Context, url string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM extractions WHERE url=? AND kind='page'`, url)
	return err
}

// parseTime reads the SQLite datetime format back.
func parseTime(s string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			return t
		}
	}
	return time.Time{}
}

// Sum is a one-line health answer for /healthz and the UI footer.
func (s *Store) Sum(ctx context.Context) (pages, crawls, running int, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT count(*) FILTER (WHERE kind='page'), count(*) FILTER (WHERE kind='crawl'), count(*) FILTER (WHERE status='running') FROM extractions`).
		Scan(&pages, &crawls, &running)
	return
}

// Package journal persists queued jobs, live progress windows, and job results
// in a single WAL-mode SQLite database so node-agent server restarts never lose state.
package journal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"node-agent/internal/transport"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS queued_jobs (
  task_id TEXT PRIMARY KEY,
  node_id TEXT NOT NULL,
  payload_json TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS job_progress (
  task_id TEXT PRIMARY KEY,
  base_offset INTEGER NOT NULL DEFAULT 0,
  chunk_data TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS job_results (
  task_id TEXT PRIMARY KEY,
  payload_json TEXT NOT NULL,
  stored_at INTEGER NOT NULL
);
`

// Store wraps the SQLite connection for node-agent server durability.
type Store struct {
	DB *sql.DB
}

// Open opens and migrates the journal database at path. Use ":memory:" in tests.
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("mkdir journal dir: %w", err)
			}
		}
		dsn = "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	} else {
		dsn = "file::memory:"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate journal: %w", err)
	}
	return &Store{DB: db}, nil
}

// DefaultPath returns $HOME/.hermes/node-agent.db, or "" if no home dir is available.
func DefaultPath() string {
	if v := strings.TrimSpace(os.Getenv("NODE_AGENT_DB_PATH")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".hermes", "node-agent.db")
}

// Close closes the underlying SQLite DB.
func (s *Store) Close() error {
	if s == nil || s.DB == nil {
		return nil
	}
	return s.DB.Close()
}

// EnqueueJob persists a queued dispatch request for nodeID.
func (s *Store) EnqueueJob(nodeID string, req transport.DispatchRequest) error {
	if s == nil || s.DB == nil || req.TaskID == "" {
		return nil
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(
		`INSERT INTO queued_jobs(task_id, node_id, payload_json, created_at) VALUES(?,?,?,?)
		 ON CONFLICT(task_id) DO UPDATE SET node_id=excluded.node_id, payload_json=excluded.payload_json, created_at=excluded.created_at`,
		req.TaskID, nodeID, string(raw), time.Now().Unix(),
	)
	return err
}

// DequeueJob removes a queued job once delivered or completed.
func (s *Store) DequeueJob(taskID string) error {
	if s == nil || s.DB == nil || taskID == "" {
		return nil
	}
	_, err := s.DB.Exec(`DELETE FROM queued_jobs WHERE task_id=?`, taskID)
	return err
}

// LoadQueuedJobs returns all persisted queued jobs grouped by node_id.
func (s *Store) LoadQueuedJobs() (map[string][]transport.DispatchRequest, error) {
	out := map[string][]transport.DispatchRequest{}
	if s == nil || s.DB == nil {
		return out, nil
	}
	rows, err := s.DB.Query(`SELECT node_id, payload_json FROM queued_jobs ORDER BY created_at ASC`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID, raw string
		if err := rows.Scan(&nodeID, &raw); err != nil {
			continue
		}
		var req transport.DispatchRequest
		if json.Unmarshal([]byte(raw), &req) == nil && req.TaskID != "" {
			out[nodeID] = append(out[nodeID], req)
		}
	}
	return out, rows.Err()
}

// SaveProgress persists the current progress window and base offset for taskID.
func (s *Store) SaveProgress(taskID string, baseOffset int, chunkData string) error {
	if s == nil || s.DB == nil || taskID == "" {
		return nil
	}
	_, err := s.DB.Exec(
		`INSERT INTO job_progress(task_id, base_offset, chunk_data, updated_at) VALUES(?,?,?,?)
		 ON CONFLICT(task_id) DO UPDATE SET base_offset=excluded.base_offset, chunk_data=excluded.chunk_data, updated_at=excluded.updated_at`,
		taskID, baseOffset, chunkData, time.Now().Unix(),
	)
	return err
}

// LoadAllProgress restores all persisted progress buffers.
func (s *Store) LoadAllProgress() (map[string]string, map[string]int, error) {
	prog := map[string]string{}
	base := map[string]int{}
	if s == nil || s.DB == nil {
		return prog, base, nil
	}
	rows, err := s.DB.Query(`SELECT task_id, base_offset, chunk_data FROM job_progress`)
	if err != nil {
		return prog, base, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, data string
		var off int
		if rows.Scan(&id, &off, &data) == nil && id != "" {
			prog[id] = data
			base[id] = off
		}
	}
	return prog, base, rows.Err()
}

// SaveResult persists a completed ResultRequest at storedAt.
func (s *Store) SaveResult(res transport.ResultRequest, storedAt time.Time) error {
	if s == nil || s.DB == nil || res.TaskID == "" {
		return nil
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(
		`INSERT INTO job_results(task_id, payload_json, stored_at) VALUES(?,?,?)
		 ON CONFLICT(task_id) DO UPDATE SET payload_json=excluded.payload_json, stored_at=excluded.stored_at`,
		res.TaskID, string(raw), storedAt.Unix(),
	)
	return err
}

// StoredResult mirrors server's storedResult for journal hydration.
type StoredResult struct {
	Result transport.ResultRequest
	At     time.Time
}

// LoadAllResults restores all persisted job results.
func (s *Store) LoadAllResults() (map[string]StoredResult, error) {
	out := map[string]StoredResult{}
	if s == nil || s.DB == nil {
		return out, nil
	}
	rows, err := s.DB.Query(`SELECT task_id, payload_json, stored_at FROM job_results`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		var ts int64
		if rows.Scan(&id, &raw, &ts) != nil {
			continue
		}
		var res transport.ResultRequest
		if json.Unmarshal([]byte(raw), &res) == nil && id != "" {
			out[id] = StoredResult{Result: res, At: time.Unix(ts, 0)}
		}
	}
	return out, rows.Err()
}

// GetResult fetches one result by taskID directly from SQLite.
func (s *Store) GetResult(taskID string) (StoredResult, bool, error) {
	if s == nil || s.DB == nil || taskID == "" {
		return StoredResult{}, false, nil
	}
	var raw string
	var ts int64
	err := s.DB.QueryRow(`SELECT payload_json, stored_at FROM job_results WHERE task_id=?`, taskID).Scan(&raw, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredResult{}, false, nil
	}
	if err != nil {
		return StoredResult{}, false, err
	}
	var res transport.ResultRequest
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return StoredResult{}, false, err
	}
	return StoredResult{Result: res, At: time.Unix(ts, 0)}, true, nil
}

// DeleteTaskState clears prior progress and results when a task is re-dispatched.
func (s *Store) DeleteTaskState(taskID string) error {
	if s == nil || s.DB == nil || taskID == "" {
		return nil
	}
	if _, err := s.DB.Exec(`DELETE FROM job_progress WHERE task_id=?`, taskID); err != nil {
		return err
	}
	if _, err := s.DB.Exec(`DELETE FROM job_results WHERE task_id=?`, taskID); err != nil {
		return err
	}
	return nil
}

// PruneResults deletes results and progress older than cutoff.
func (s *Store) PruneResults(cutoff time.Time) error {
	if s == nil || s.DB == nil {
		return nil
	}
	ts := cutoff.Unix()
	if _, err := s.DB.Exec(`DELETE FROM job_results WHERE stored_at < ?`, ts); err != nil {
		return err
	}
	_, err := s.DB.Exec(`DELETE FROM job_progress WHERE updated_at < ?`, ts)
	return err
}

package journal

import (
	"path/filepath"
	"testing"
	"time"

	"node-agent/internal/transport"
)

func TestJournalPersistenceAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "node-agent.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	req := transport.DispatchRequest{
		TaskID:    "t_1",
		Board:     "main",
		Message:   "run tests",
		Workspace: "/tmp/ws",
		Executor:  "exec",
	}
	if err := s.EnqueueJob("mac", req); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := s.SaveProgress("t_1", 128, "hello stream\n"); err != nil {
		t.Fatalf("save progress: %v", err)
	}
	res := transport.ResultRequest{
		TaskID:     "t_1",
		Success:    true,
		Output:     "all green",
		DurationMs: 420,
	}
	now := time.Now().Truncate(time.Second)
	if err := s.SaveResult(res, now); err != nil {
		t.Fatalf("save result: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()

	jobs, err := s2.LoadQueuedJobs()
	if err != nil || len(jobs["mac"]) != 1 || jobs["mac"][0].TaskID != "t_1" {
		t.Fatalf("queued jobs mismatch: %+v err=%v", jobs, err)
	}
	prog, base, err := s2.LoadAllProgress()
	if err != nil || prog["t_1"] != "hello stream\n" || base["t_1"] != 128 {
		t.Fatalf("progress mismatch: prog=%+v base=%+v err=%v", prog, base, err)
	}
	results, err := s2.LoadAllResults()
	if err != nil || !results["t_1"].Result.Success || results["t_1"].Result.Output != "all green" {
		t.Fatalf("results mismatch: %+v err=%v", results, err)
	}

	if err := s2.DequeueJob("t_1"); err != nil {
		t.Fatalf("dequeue: %v", err)
	}
	if err := s2.PruneResults(now.Add(1 * time.Hour)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	resultsAfter, _ := s2.LoadAllResults()
	if len(resultsAfter) != 0 {
		t.Fatalf("expected pruned results, got %+v", resultsAfter)
	}
}

package server

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

// Two servers pointed at one state file must not both write it: the second
// lockState fails while the first holds the flock.
func TestStateLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := DefaultConfig()
	cfg.StateFile = path
	a := New(cfg, log)
	unlock, err := a.lockState()
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}

	b := New(cfg, log)
	if _, err := b.lockState(); err == nil {
		t.Fatal("second lock succeeded while first held")
	}

	unlock()

	unlock2, err := b.lockState()
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	unlock2()
}

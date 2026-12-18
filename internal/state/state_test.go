package state

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/alekssro/notes-bridge/internal/lifeos"
)

func TestFlushPendingAndPersistence(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	st, err := Load(statePath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	payload := lifeos.IngestPayload{
		SourceID: "obs-retry-1",
		Title:    "Retry me",
		Origin:   "OBSIDIAN",
		Actions:  []lifeos.Action{{Kind: "task", Text: "Task 1"}},
	}
	if err := st.EnqueuePending(payload); err != nil {
		t.Fatalf("EnqueuePending: %v", err)
	}

	reloaded, err := Load(statePath)
	if err != nil || len(reloaded.SnapshotPending()) != 1 {
		t.Fatalf("expected persisted pending item, err=%v count=%d", err, len(reloaded.SnapshotPending()))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(lifeos.IngestResponse{Created: 1})
	}))
	defer srv.Close()

	client := lifeos.NewClient(srv.URL, "secret")
	flushed, failed := FlushPending(context.Background(), reloaded, client)
	if flushed != 1 || failed != 0 || len(reloaded.SnapshotPending()) != 0 {
		t.Fatalf("unexpected FlushPending: flushed=%d failed=%d remaining=%d", flushed, failed, len(reloaded.SnapshotPending()))
	}
}

package scanner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alekssro/notes-bridge/internal/config"
	"github.com/alekssro/notes-bridge/internal/lifeos"
	"github.com/alekssro/notes-bridge/internal/state"
)

func TestExtractMarkers(t *testing.T) {
	md := `# Reunión
- [ ] Pedir presupuesto 📅 2026-12-20
* [x] Ya hecha
- [ ] Llamar a Ana a las 9:30 #reminder
Dentista 2026-12-22 17:00 #event

` + "```markdown\n- [ ] Ignorar en bloque de código\n```\n"

	actions := ExtractMarkers(md)
	if len(actions) != 3 {
		t.Fatalf("expected 3 actions, got %d: %+v", len(actions), actions)
	}
	if actions[0].Kind != "task" || actions[0].Date == nil || *actions[0].Date != "2026-12-20" || actions[0].Text != "Pedir presupuesto" {
		t.Fatalf("unexpected action 0: %+v", actions[0])
	}
	if actions[1].Kind != "reminder" || actions[1].Time == nil || *actions[1].Time != "09:30" {
		t.Fatalf("unexpected action 1: %+v", actions[1])
	}
	if actions[2].Kind != "event" || actions[2].Date == nil || *actions[2].Date != "2026-12-22" || actions[2].Time == nil || *actions[2].Time != "17:00" {
		t.Fatalf("unexpected action 2: %+v", actions[2])
	}
}

func TestScanOnceWithAIAndIdempotency(t *testing.T) {
	vault := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "state.json")
	if err := os.MkdirAll(filepath.Join(vault, "Meetings"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vault, "Journal-RM"), 0o755); err != nil {
		t.Fatal(err)
	}

	notePath := filepath.Join(vault, "Meetings", "sync.md")
	if err := os.WriteFile(notePath, []byte("# Sync\n- [ ] Pedir presupuesto\nAcordamos revisar contrato el viernes.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Excluded folder should be ignored
	if err := os.WriteFile(filepath.Join(vault, "Journal-RM", "skip.md"), []byte("- [ ] Ignorar\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Mock Ollama returning one duplicate checkbox action and one new AI action
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]any{
				"content": `{"summary":"Resumen reunión","actions":[{"kind":"task","text":"Pedir presupuesto"},{"kind":"task","text":"Revisar contrato","date":"2026-12-25"}]}`,
			},
		})
	}))
	defer ollamaSrv.Close()

	var mu sync.Mutex
	var payloads []lifeos.IngestPayload
	failLifeOS := false

	lifeosSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if failLifeOS {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var p lifeos.IngestPayload
		_ = json.NewDecoder(r.Body).Decode(&p)
		payloads = append(payloads, p)
		_ = json.NewEncoder(w).Encode(lifeos.IngestResponse{Created: len(p.Actions)})
	}))
	defer lifeosSrv.Close()

	st, err := state.Load(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		VaultDir:          vault,
		LifeOSURL:         lifeosSrv.URL,
		LifeOSAPIKey:      "k",
		OllamaURL:         ollamaSrv.URL,
		OllamaTextModel:   "gemma4:e4b",
		OllamaTimeout:     10 * time.Second,
		AIFolders:         []string{"Meetings"},
		ExcludeFolders:    []string{".obsidian", "Journal-RM"},
		ScanAllCheckboxes: true,
		Location:          time.UTC,
	}

	sc := New(cfg, st, lifeos.NewClient(cfg.LifeOSURL, cfg.LifeOSAPIKey))
	res1, err := sc.ScanOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("scan 1: %v", err)
	}
	if res1.FilesScanned != 1 || res1.FilesChanged != 1 || res1.ActionsPosted != 2 {
		t.Fatalf("unexpected scan 1 result: %+v", res1)
	}

	// Edit note with unrelated text + one new checkbox -> previously sent actions are NOT re-posted
	if err := os.WriteFile(notePath, []byte("# Sync\n- [ ] Pedir presupuesto\nAcordamos revisar contrato el viernes.\nNota adicional.\n- [ ] Nueva tarea\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := sc.ScanOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("scan 2: %v", err)
	}
	if res2.ActionsPosted != 1 {
		t.Fatalf("expected only 1 new action on edit, got %+v", res2)
	}

	// Simulate Life OS outage -> pending queue -> next scan flushes it
	mu.Lock()
	failLifeOS = true
	mu.Unlock()
	if err := os.WriteFile(filepath.Join(vault, "todo.md"), []byte("- [ ] Encolar offline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = sc.ScanOnce(context.Background(), false)
	if len(st.SnapshotPending()) != 1 {
		t.Fatalf("expected 1 pending payload, got %d", len(st.SnapshotPending()))
	}

	mu.Lock()
	failLifeOS = false
	mu.Unlock()
	res3, _ := sc.ScanOnce(context.Background(), false)
	if res3.PendingFlushed != 1 || len(st.SnapshotPending()) != 0 {
		t.Fatalf("expected pending flushed, got res=%+v pending=%d", res3, len(st.SnapshotPending()))
	}
}

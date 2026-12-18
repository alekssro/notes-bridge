package remarkable

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alekssro/notes-bridge/internal/config"
	"github.com/alekssro/notes-bridge/internal/lifeos"
	"github.com/alekssro/notes-bridge/internal/state"
)

func TestScanNotebooksAndSafeTar(t *testing.T) {
	src := t.TempDir()
	// Folder + notebook using cPages ordering
	_ = os.WriteFile(filepath.Join(src, "folder-1.metadata"), []byte(`{"type":"CollectionType","visibleName":"Trabajo"}`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "nb-1.metadata"), []byte(`{"type":"DocumentType","visibleName":"Reuniones","parent":"folder-1","lastModified":"1700000000"}`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "nb-1.content"), []byte(`{"fileType":"notebook","cPages":{"pages":[{"id":"p2","idx":{"value":"bb"}},{"id":"p1","idx":{"value":"aa"}},{"id":"del","deleted":{"value":1},"idx":{"value":"cc"}}]}}`), 0o644)
	// Trashed notebook should be skipped
	_ = os.WriteFile(filepath.Join(src, "nb-trash.metadata"), []byte(`{"type":"DocumentType","visibleName":"Trash","parent":"trash"}`), 0o644)

	nbs, err := ScanNotebooks(src)
	if err != nil {
		t.Fatalf("ScanNotebooks: %v", err)
	}
	if len(nbs) != 1 || nbs[0].UUID != "nb-1" {
		t.Fatalf("unexpected notebooks: %+v", nbs)
	}
	if strings.Join(nbs[0].Pages, ",") != "p1,p2" {
		t.Fatalf("unexpected page order: %v", nbs[0].Pages)
	}
	if !InFolder(nbs[0], "trabajo") || InFolder(nbs[0], "personal") {
		t.Fatalf("InFolder check failed: path=%v", nbs[0].Path)
	}

	// SafeExtractTar refuses traversal & absolute paths
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data string
	}{
		{"../evil.txt", "bad"},
		{"/etc/passwd", "bad"},
		{"./ok/good.txt", "hello"},
	} {
		_ = tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.data))})
		_, _ = tw.Write([]byte(entry.data))
	}
	_ = tw.Close()

	dest := t.TempDir()
	n, err := SafeExtractTar(&buf, dest)
	if err != nil || n != 1 {
		t.Fatalf("SafeExtractTar expected 1 file, got n=%d err=%v", n, err)
	}
	got, _ := os.ReadFile(filepath.Join(dest, "ok", "good.txt"))
	if string(got) != "hello" {
		t.Fatalf("unexpected extracted content: %q", string(got))
	}
}

func TestCleanMergeWriteAndDistill(t *testing.T) {
	badDate := "2026-02-31"
	goodDate := "2026-12-22"
	badTime := "25:99"
	goodTime := "9:05"
	confOutOfRange := 7.0
	confValid := 0.9

	cleaned := CleanPage(PageResult{
		Title: "  Reunión  ",
		Tags:  []string{"Mi Tag", "OK!"},
		Actions: []lifeos.Action{
			{Kind: "idea", Text: "skip"},
			{Kind: "task", Text: "Task A", Date: &badDate, Time: &badTime, Confidence: &confOutOfRange},
			{Kind: "EVENT", Text: "Dentista", Date: &goodDate, Time: &goodTime, Confidence: &confValid},
		},
	})
	if len(cleaned.Actions) != 2 {
		t.Fatalf("expected 2 cleaned actions, got %+v", cleaned.Actions)
	}
	if cleaned.Actions[0].Date != nil || cleaned.Actions[0].Time != nil || cleaned.Actions[0].Confidence != nil {
		t.Fatalf("expected invalid date/time/conf dropped, got %+v", cleaned.Actions[0])
	}
	if *cleaned.Actions[1].Time != "09:05" {
		t.Fatalf("expected padded time 09:05, got %v", *cleaned.Actions[1].Time)
	}

	merged := MergePages([]PageResult{
		cleaned,
		{Title: "Page 2", Summary: "Resumen 2", Transcription: "Texto 2", Actions: cleaned.Actions},
	})
	if len(merged.Actions) != 2 {
		t.Fatalf("expected deduped actions, got %d", len(merged.Actions))
	}

	vault := t.TempDir()
	cfg := config.Config{VaultDir: vault, RmNotesSubdir: "Journal-RM"}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	nb := Notebook{UUID: "abc12345", Name: "Cuaderno"}

	p1, err := WriteNote(cfg, nb, merged, []string{"img1.png"}, "rm-abc-1", now)
	if err != nil {
		t.Fatalf("WriteNote 1: %v", err)
	}
	p2, err := WriteNote(cfg, nb, merged, []string{"img1.png"}, "rm-abc-2", now)
	if err != nil {
		t.Fatalf("WriteNote 2: %v", err)
	}
	if p1 == p2 || !strings.HasSuffix(p2, "-2.md") {
		t.Fatalf("expected non-overwriting suffix -2, got p1=%s p2=%s", p1, p2)
	}

	// Mock Ollama vision server
	pngPath := filepath.Join(t.TempDir(), "page.png")
	_ = os.WriteFile(pngPath, []byte("fakepng"), 0o644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]any{
				"content": `{"title":"Notas","transcription":"Hola","summary":"Breve","tags":["test"],"actions":[{"kind":"task","text":"Llamar"}]}`,
			},
		})
	}))
	defer srv.Close()

	st, _ := state.Load(filepath.Join(t.TempDir(), "state.json"))
	ing := New(config.Config{OllamaURL: srv.URL, RmVisionModel: "gemma4:e4b", OllamaTimeout: 5 * time.Second}, st, nil)
	res, err := ing.DistillPage(context.Background(), pngPath, now)
	if err != nil {
		t.Fatalf("DistillPage: %v", err)
	}
	if res.Title != "Notas" || len(res.Actions) != 1 || res.Actions[0].Text != "Llamar" {
		t.Fatalf("unexpected DistillPage result: %+v", res)
	}
}

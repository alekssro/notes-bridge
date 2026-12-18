package notes

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriterDailyAndInbox(t *testing.T) {
	vault := t.TempDir()
	loc, _ := time.LoadLocation("Europe/Madrid")
	w := NewWriter(vault, "Daily", "Inbox", loc)

	// 1. Daily note creation & append
	rel1, err := w.Write(WriteRequest{
		Content:   "Revisar logs de Ollama",
		Tags:      []string{"#Homelab", "infra"},
		Target:    "daily",
		CreatedAt: "2026-12-18T10:15:00+01:00",
	})
	if err != nil {
		t.Fatalf("daily write 1: %v", err)
	}
	if rel1 != "Daily/2026-12-18.md" {
		t.Fatalf("unexpected daily path: %q", rel1)
	}

	url := "https://example.com/k3s"
	_, err = w.Write(WriteRequest{
		Title:     "K3s article",
		Content:   "Good storage notes",
		Target:    "daily",
		URL:       &url,
		CreatedAt: "2026-12-18T11:30:00+01:00",
	})
	if err != nil {
		t.Fatalf("daily write 2: %v", err)
	}

	dailyBytes, err := os.ReadFile(filepath.Join(vault, "Daily/2026-12-18.md"))
	if err != nil {
		t.Fatalf("read daily: %v", err)
	}
	dailyStr := string(dailyBytes)
	if !strings.Contains(dailyStr, "# 2026-12-18") ||
		!strings.Contains(dailyStr, "- **10:15** — Revisar logs de Ollama #homelab #infra") ||
		!strings.Contains(dailyStr, "- **11:30** — **K3s article**: Good storage notes (https://example.com/k3s)") {
		t.Fatalf("unexpected daily contents:\n%s", dailyStr)
	}

	// 2. Inbox note creation + collision suffix -2
	in1, err := w.Write(WriteRequest{
		Title:     "Reunión k3s",
		Content:   "Notas detalladas",
		Tags:      []string{"homelab"},
		Target:    "inbox",
		Source:    "SHARE_TARGET",
		URL:       &url,
		CreatedAt: "2026-12-18T12:00:00+01:00",
	})
	if err != nil {
		t.Fatalf("inbox write 1: %v", err)
	}
	if in1 != "Inbox/2026-12-18-reunion-k3s.md" {
		t.Fatalf("unexpected inbox path: %q", in1)
	}

	in2, err := w.Write(WriteRequest{
		Title:     "Reunión k3s",
		Content:   "Segunda versión",
		Target:    "inbox",
		CreatedAt: "2026-12-18T12:05:00+01:00",
	})
	if err != nil {
		t.Fatalf("inbox write 2: %v", err)
	}
	if in2 != "Inbox/2026-12-18-reunion-k3s-2.md" {
		t.Fatalf("expected collision suffix -2, got %q", in2)
	}

	inboxBytes, err := os.ReadFile(filepath.Join(vault, in1))
	if err != nil {
		t.Fatalf("read inbox: %v", err)
	}
	inboxStr := string(inboxBytes)
	if !strings.Contains(inboxStr, "source: \"share_target\"") ||
		!strings.Contains(inboxStr, "tags: [inbox, homelab]") ||
		!strings.Contains(inboxStr, "url: \"https://example.com/k3s\"") {
		t.Fatalf("unexpected inbox frontmatter:\n%s", inboxStr)
	}

	// 3. Invalid target & empty content
	if _, err := w.Write(WriteRequest{Content: "x", Target: "../escape"}); err == nil {
		t.Fatal("expected error for invalid target")
	}
	if _, err := w.Write(WriteRequest{Target: "daily"}); err == nil {
		t.Fatal("expected error for empty content")
	}
}

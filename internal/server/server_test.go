package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alekssro/notes-bridge/internal/notes"
)

func TestServerEndpointsAndAuth(t *testing.T) {
	vault := t.TempDir()
	w := notes.NewWriter(vault, "Daily", "Inbox", time.UTC)
	srv := New("secret-token", w, nil, nil)

	// GET /health does not require auth
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /health, got %d", rec.Code)
	}

	// POST /notes without auth -> 401
	req = httptest.NewRequest(http.MethodPost, "/notes", bytes.NewBufferString(`{"content":"hola"}`))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// POST /notes with wrong token -> 401
	req = httptest.NewRequest(http.MethodPost, "/notes", bytes.NewBufferString(`{"content":"hola"}`))
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", rec.Code)
	}

	// POST /notes invalid JSON -> 400
	req = httptest.NewRequest(http.MethodPost, "/notes", bytes.NewBufferString(`{bad`))
	req.Header.Set("Authorization", "Bearer secret-token")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid JSON, got %d", rec.Code)
	}

	// POST /notes valid daily note -> 200 + path
	req = httptest.NewRequest(http.MethodPost, "/notes", bytes.NewBufferString(`{"content":"Test note","target":"daily","createdAt":"2026-12-18T09:00:00Z"}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK   bool   `json:"ok"`
		Path string `json:"path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.OK || resp.Path != "Daily/2026-12-18.md" {
		t.Fatalf("unexpected response: %s", rec.Body.String())
	}
}

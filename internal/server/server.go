package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/alekssro/notes-bridge/internal/notes"
	"github.com/alekssro/notes-bridge/internal/remarkable"
	"github.com/alekssro/notes-bridge/internal/scanner"
)

type Server struct {
	version    string
	token      string
	writer     *notes.Writer
	scanner    *scanner.Scanner
	remarkable *remarkable.Ingestor
	mux        *http.ServeMux
}

func New(token string, writer *notes.Writer, sc *scanner.Scanner, rm *remarkable.Ingestor) *Server {
	s := &Server{
		version:    "dev",
		token:      strings.TrimSpace(token),
		writer:     writer,
		scanner:    sc,
		remarkable: rm,
		mux:        http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) SetVersion(v string) {
	if trimmed := strings.TrimSpace(v); trimmed != "" {
		s.version = trimmed
	}
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("POST /notes", s.withAuth(s.handleCreateNote))
	s.mux.HandleFunc("POST /scan", s.withAuth(s.handleScan))
	s.mux.HandleFunc("POST /sync/remarkable", s.withAuth(s.handleSyncRemarkable))
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" {
			auth := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if !strings.HasPrefix(auth, prefix) {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
				return
			}
			got := strings.TrimSpace(strings.TrimPrefix(auth, prefix))
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": s.version})
}

func (s *Server) handleCreateNote(w http.ResponseWriter, r *http.Request) {
	if s.writer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "note writer not configured"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}

	var req notes.WriteRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}

	relPath, err := s.writer.Write(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": relPath})
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	if s.scanner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "vault scanner not configured"})
		return
	}
	res, err := s.scanner.ScanOnce(r.Context(), false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleSyncRemarkable(w http.ResponseWriter, r *http.Request) {
	if s.remarkable == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "remarkable ingestor not configured"})
		return
	}
	res, err := s.remarkable.Run(context.WithoutCancel(r.Context()), "", false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

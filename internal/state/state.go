package state

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"

	"github.com/alekssro/notes-bridge/internal/lifeos"
)

type FileState struct {
	SHA256 string `json:"sha256"`
	Mtime  int64  `json:"mtime"`
}

type State struct {
	mu          sync.Mutex
	path        string
	Files       map[string]FileState           `json:"files"`
	SentActions map[string]string              `json:"sentActions"`
	RmPages     map[string]string              `json:"pages"`
	RmDocs      map[string]int64               `json:"docs"`
	Pending     map[string]lifeos.IngestPayload `json:"pending"`
}

func Load(path string) (*State, error) {
	s := &State{
		path:        path,
		Files:       map[string]FileState{},
		SentActions: map[string]string{},
		RmPages:     map[string]string{},
		RmDocs:      map[string]int64{},
		Pending:     map[string]lifeos.IngestPayload{},
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}

	if len(raw) > 0 {
		if err := json.Unmarshal(raw, s); err != nil {
			return s, err
		}
	}
	s.ensureMaps()
	return s, nil
}

func (s *State) ensureMaps() {
	if s.Files == nil {
		s.Files = map[string]FileState{}
	}
	if s.SentActions == nil {
		s.SentActions = map[string]string{}
	}
	if s.RmPages == nil {
		s.RmPages = map[string]string{}
	}
	if s.RmDocs == nil {
		s.RmDocs = map[string]int64{}
	}
	if s.Pending == nil {
		s.Pending = map[string]lifeos.IngestPayload{}
	}
}

func (s *State) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *State) saveLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *State) WithLock(fn func(st *State)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMaps()
	fn(s)
	return s.saveLocked()
}

func (s *State) SnapshotPending() map[string]lifeos.IngestPayload {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]lifeos.IngestPayload, len(s.Pending))
	for k, v := range s.Pending {
		out[k] = v
	}
	return out
}

func (s *State) EnqueuePending(payload lifeos.IngestPayload) error {
	return s.WithLock(func(st *State) {
		st.Pending[payload.SourceID] = payload
	})
}

func (s *State) DeletePending(sourceID string) error {
	return s.WithLock(func(st *State) {
		delete(st.Pending, sourceID)
	})
}

// FlushPending attempts to send queued payloads to Life OS, deleting those that succeed.
func FlushPending(ctx context.Context, st *State, client *lifeos.Client) (flushed int, failed int) {
	if client == nil || !client.Configured() {
		return 0, 0
	}
	pending := st.SnapshotPending()
	for sourceID, payload := range pending {
		res, err := client.IngestNotes(ctx, payload)
		if err != nil {
			log.Printf("[lifeos] pending %s retry failed: %v", sourceID, err)
			failed++
			continue
		}
		log.Printf("[lifeos] posted %s: created=%d skipped=%d", sourceID, res.Created, res.Skipped)
		if err := st.DeletePending(sourceID); err != nil {
			log.Printf("[lifeos] failed to delete pending %s: %v", sourceID, err)
		}
		flushed++
	}
	return flushed, failed
}

package lifeos

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIngestNotes(t *testing.T) {
	var gotAuth string
	var gotPayload IngestPayload

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Fatalf("decode: %v", err)
		}
		_ = json.NewEncoder(w).Encode(IngestResponse{Created: 1, Skipped: 0})
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "api-secret")
	res, err := c.IngestNotes(context.Background(), IngestPayload{
		SourceID: "obs-1234",
		Title:    "Test",
		Origin:   "OBSIDIAN",
		Actions:  []Action{{Kind: "task", Text: "Comprar leche"}},
	})
	if err != nil {
		t.Fatalf("IngestNotes: %v", err)
	}
	if gotAuth != "Bearer api-secret" || gotPayload.SourceID != "obs-1234" || res.Created != 1 {
		t.Fatalf("unexpected result: auth=%q payload=%+v res=%+v", gotAuth, gotPayload, res)
	}
}

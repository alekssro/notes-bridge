package lifeos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type Action struct {
	Kind       string   `json:"kind"`
	Text       string   `json:"text"`
	Date       *string  `json:"date"`
	Time       *string  `json:"time"`
	EndTime    *string  `json:"endTime"`
	Location   *string  `json:"location"`
	Confidence *float64 `json:"confidence"`
}

type IngestPayload struct {
	SourceID string   `json:"sourceId"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary"`
	NotePath string   `json:"notePath"`
	Origin   string   `json:"origin"`
	Actions  []Action `json:"actions"`
}

type IngestResponse struct {
	Created  int      `json:"created"`
	Skipped  int      `json:"skipped"`
	Warnings []string `json:"warnings"`
}

type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

func NewClient(baseURL, apiKey string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:  strings.TrimSpace(apiKey),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (c *Client) Configured() bool {
	return c != nil && c.baseURL != ""
}

func (c *Client) IngestNotes(ctx context.Context, payload IngestPayload) (IngestResponse, error) {
	if !c.Configured() {
		return IngestResponse{}, fmt.Errorf("LIFEOS_URL is not configured")
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return IngestResponse{}, fmt.Errorf("marshal payload: %w", err)
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.baseURL+"/api/ingest/notes",
		bytes.NewReader(raw),
	)
	if err != nil {
		return IngestResponse{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return IngestResponse{}, fmt.Errorf("post to lifeos: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return IngestResponse{}, fmt.Errorf("lifeos HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out IngestResponse
	if len(body) > 0 {
		if err := json.Unmarshal(body, &out); err != nil {
			return IngestResponse{}, fmt.Errorf("decode lifeos response: %w", err)
		}
	}
	return out, nil
}

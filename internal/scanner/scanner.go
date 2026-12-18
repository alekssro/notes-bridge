package scanner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/alekssro/notes-bridge/internal/config"
	"github.com/alekssro/notes-bridge/internal/lifeos"
	"github.com/alekssro/notes-bridge/internal/state"
)

type ScanResult struct {
	FilesScanned   int `json:"filesScanned"`
	FilesChanged   int `json:"filesChanged"`
	ActionsFound   int `json:"actionsFound"`
	ActionsPosted  int `json:"actionsPosted"`
	PendingFlushed int `json:"pendingFlushed"`
}

type Scanner struct {
	mu     sync.Mutex
	cfg    config.Config
	state  *state.State
	client *lifeos.Client
	http   *http.Client
}

func New(cfg config.Config, st *state.State, client *lifeos.Client) *Scanner {
	timeout := cfg.OllamaTimeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Scanner{
		cfg:    cfg,
		state:  st,
		client: client,
		http:   &http.Client{Timeout: timeout},
	}
}

func (s *Scanner) ScanOnce(ctx context.Context, dryRun bool) (ScanResult, error) {
	var res ScanResult
	if strings.TrimSpace(s.cfg.VaultDir) == "" {
		return res, fmt.Errorf("VAULT_DIR is not configured")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !dryRun {
		flushed, _ := state.FlushPending(ctx, s.state, s.client)
		res.PendingFlushed = flushed
	}

	excluded := make(map[string]bool, len(s.cfg.ExcludeFolders))
	for _, f := range s.cfg.ExcludeFolders {
		excluded[strings.ToLower(strings.TrimSpace(f))] = true
	}
	aiFolders := make(map[string]bool, len(s.cfg.AIFolders))
	for _, f := range s.cfg.AIFolders {
		aiFolders[strings.ToLower(strings.TrimSpace(f))] = true
	}

	now := time.Now().In(s.cfg.Location)

	err := filepath.WalkDir(s.cfg.VaultDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := d.Name()
		if d.IsDir() {
			if path != s.cfg.VaultDir && (strings.HasPrefix(name, ".") || excluded[strings.ToLower(name)]) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(name), ".md") {
			return nil
		}

		res.FilesScanned++
		rel, err := filepath.Rel(s.cfg.VaultDir, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)

		rawBytes, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(rawBytes)
		fileHash := hex.EncodeToString(sum[:])

		var prevHash string
		_ = s.state.WithLock(func(st *state.State) {
			prevHash = st.Files[relSlash].SHA256
		})
		if prevHash == fileHash {
			return nil
		}
		res.FilesChanged++

		content := string(rawBytes)
		var actions []lifeos.Action
		if s.cfg.ScanAllCheckboxes {
			actions = append(actions, ExtractMarkers(content)...)
		}

		summary := ""
		if inFolderSet(relSlash, aiFolders) && s.cfg.OllamaURL != "" {
			aiSummary, aiActions, aiErr := s.extractWithOllama(ctx, relSlash, content, now)
			if aiErr != nil {
				log.Printf("[scanner] Ollama skipped for %s: %v", relSlash, aiErr)
			} else {
				summary = aiSummary
				actions = append(actions, aiActions...)
			}
		}

		actions = dedupActions(actions)
		res.ActionsFound += len(actions)

		var fresh []lifeos.Action
		var freshKeys []string
		_ = s.state.WithLock(func(st *state.State) {
			for _, a := range actions {
				k := actionKey(relSlash, a)
				if _, seen := st.SentActions[k]; !seen {
					fresh = append(fresh, a)
					freshKeys = append(freshKeys, k)
				}
			}
		})

		info, _ := d.Info()
		var mtime int64
		if info != nil {
			mtime = info.ModTime().Unix()
		}

		if len(fresh) == 0 {
			if !dryRun {
				_ = s.state.WithLock(func(st *state.State) {
					st.Files[relSlash] = state.FileState{SHA256: fileHash, Mtime: mtime}
				})
			}
			return nil
		}

		noteTitle := extractTitle(relSlash, content)
		if summary == "" {
			summary = fmt.Sprintf("Extracted %d action(s) from %s", len(fresh), relSlash)
		}

		// Chunk to max 25 actions per Life OS payload
		for start := 0; start < len(fresh); start += 25 {
			end := start + 25
			if end > len(fresh) {
				end = len(fresh)
			}
			batch := fresh[start:end]
			batchHash := shortBatchHash(relSlash, batch)
			sourceID := fmt.Sprintf("obs-%s-%s", fileHash[:8], batchHash)

			payload := lifeos.IngestPayload{
				SourceID: sourceID,
				Title:    noteTitle,
				Summary:  summary,
				NotePath: relSlash,
				Origin:   "OBSIDIAN",
				Actions:  batch,
			}

			if dryRun {
				log.Printf("[scanner] dry-run payload %s: %d action(s)", sourceID, len(batch))
				res.ActionsPosted += len(batch)
				continue
			}

			if s.client != nil && s.client.Configured() {
				ingestRes, postErr := s.client.IngestNotes(ctx, payload)
				if postErr != nil {
					log.Printf("[scanner] Life OS post failed (%s), queued pending: %v", sourceID, postErr)
					_ = s.state.EnqueuePending(payload)
				} else {
					log.Printf("[scanner] posted %s (%s): created=%d skipped=%d", relSlash, sourceID, ingestRes.Created, ingestRes.Skipped)
					res.ActionsPosted += len(batch)
				}
			}
		}

		if !dryRun {
			ts := time.Now().UTC().Format(time.RFC3339)
			_ = s.state.WithLock(func(st *state.State) {
				for _, k := range freshKeys {
					st.SentActions[k] = ts
				}
				st.Files[relSlash] = state.FileState{SHA256: fileHash, Mtime: mtime}
			})
		}

		return nil
	})

	return res, err
}

var (
	fenceRE       = regexp.MustCompile("^\\s*(```|~~~)")
	checkboxRE    = regexp.MustCompile(`^\s*(?:[-*]|\d+\.)\s+\[\s\]\s+(.+)$`)
	checkedRE     = regexp.MustCompile(`^\s*(?:[-*]|\d+\.)\s+\[[xX]\]\s+`)
	markerTagRE   = regexp.MustCompile(`(?i)#(task|todo|action|event|reminder)\b`)
	emojiDateRE   = regexp.MustCompile(`(?:📅|🗓️?)\s*(\d{4}-\d{2}-\d{2})`)
	duePrefixDate = regexp.MustCompile(`(?i)(?:due:|@)\s*(\d{4}-\d{2}-\d{2})`)
	isoDateRE     = regexp.MustCompile(`\b(\d{4}-\d{2}-\d{2})\b`)
	prefixedTime  = regexp.MustCompile(`(?i)(?:at|a las|@)\s*([01]?\d|2[0-3]):([0-5]\d)\b`)
	plainTimeRE   = regexp.MustCompile(`\b([01]?\d|2[0-3]):([0-5]\d)\b`)
	multiSpaceRE  = regexp.MustCompile(`\s+`)
)

// ExtractMarkers deterministically extracts unchecked checkboxes and #task/#event/#reminder lines.
func ExtractMarkers(content string) []lifeos.Action {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var actions []lifeos.Action
	inFence := false

	for _, rawLine := range lines {
		if fenceRE.MatchString(rawLine) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if checkedRE.MatchString(rawLine) {
			continue
		}

		var body string
		var matched bool
		if m := checkboxRE.FindStringSubmatch(rawLine); m != nil {
			body = m[1]
			matched = true
		} else if markerTagRE.MatchString(rawLine) {
			body = strings.TrimLeft(strings.TrimSpace(rawLine), "-* ")
			matched = true
		}
		if !matched {
			continue
		}

		kind := "task"
		for _, tagMatch := range markerTagRE.FindAllStringSubmatch(body, -1) {
			tag := strings.ToLower(tagMatch[1])
			if tag == "event" {
				kind = "event"
				break
			}
			if tag == "reminder" {
				kind = "reminder"
			}
		}

		var datePtr *string
		if m := emojiDateRE.FindStringSubmatch(body); m != nil && validISODate(m[1]) {
			d := m[1]
			datePtr = &d
			body = strings.Replace(body, m[0], " ", 1)
		} else if m := duePrefixDate.FindStringSubmatch(body); m != nil && validISODate(m[1]) {
			d := m[1]
			datePtr = &d
			body = strings.Replace(body, m[0], " ", 1)
		} else if m := isoDateRE.FindStringSubmatch(body); m != nil && validISODate(m[1]) {
			d := m[1]
			datePtr = &d
		}

		var timePtr *string
		if m := prefixedTime.FindStringSubmatch(body); m != nil {
			t := fmt.Sprintf("%02s:%s", m[1], m[2])
			if len(m[1]) == 1 {
				t = "0" + m[1] + ":" + m[2]
			}
			timePtr = &t
		} else if m := plainTimeRE.FindStringSubmatch(body); m != nil {
			t := m[1] + ":" + m[2]
			if len(m[1]) == 1 {
				t = "0" + t
			}
			timePtr = &t
		}

		clean := markerTagRE.ReplaceAllString(body, " ")
		clean = multiSpaceRE.ReplaceAllString(clean, " ")
		clean = strings.TrimSpace(clean)
		if clean == "" {
			continue
		}
		if len([]rune(clean)) > 300 {
			clean = string([]rune(clean)[:300])
		}

		conf := 0.95
		actions = append(actions, lifeos.Action{
			Kind:       kind,
			Text:       clean,
			Date:       datePtr,
			Time:       timePtr,
			Confidence: &conf,
		})
	}

	return actions
}

var aiTextSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"summary": map[string]any{"type": "string"},
		"actions": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind":       map[string]any{"type": "string", "enum": []string{"task", "reminder", "event"}},
					"text":       map[string]any{"type": "string"},
					"date":       map[string]any{"type": []string{"string", "null"}},
					"time":       map[string]any{"type": []string{"string", "null"}},
					"endTime":    map[string]any{"type": []string{"string", "null"}},
					"location":   map[string]any{"type": []string{"string", "null"}},
					"confidence": map[string]any{"type": "number"},
				},
				"required": []string{"kind", "text"},
			},
		},
	},
	"required": []string{"summary", "actions"},
}

var weekdaysES = []string{"domingo", "lunes", "martes", "miércoles", "jueves", "viernes", "sábado"}

func (s *Scanner) extractWithOllama(ctx context.Context, relPath, content string, now time.Time) (string, []lifeos.Action, error) {
	bodyText := stripFrontmatter(content)
	if strings.TrimSpace(bodyText) == "" {
		return "", nil, nil
	}
	if len([]rune(bodyText)) > 6000 {
		bodyText = string([]rune(bodyText)[:6000])
	}

	prompt := fmt.Sprintf(
		"You are a bilingual (Spanish + English) assistant extracting concrete actions from an Obsidian note (%s).\n"+
			"Today is %s %s (%s).\n\n"+
			"Return ONLY JSON with:\n"+
			"- \"summary\": 1-2 sentence summary of the note\n"+
			"- \"actions\": explicit tasks, reminders, or scheduled events mentioned in the note. Do not invent actions.\n"+
			"  Each action: kind = \"task\" | \"reminder\" | \"event\", text, date (YYYY-MM-DD resolved from today, or null), time (24h HH:MM or null), endTime (or null), location (or null), confidence (0..1).\n"+
			"Note content:\n---\n%s\n---",
		relPath,
		now.Format("Monday"),
		now.Format("2006-01-02"),
		weekdaysES[now.Weekday()],
		bodyText,
	)

	reqBody := map[string]any{
		"model":   s.cfg.OllamaTextModel,
		"stream":  false,
		"format":  aiTextSchema,
		"options": map[string]any{"temperature": 0},
		"messages": []map[string]any{
			{"role": "user", "content": prompt},
		},
	}

	raw, err := json.Marshal(reqBody)
	if err != nil {
		return "", nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.OllamaURL+"/api/chat", bytes.NewReader(raw))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.http.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil, fmt.Errorf("ollama HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var chatResp struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(respBytes, &chatResp); err != nil {
		return "", nil, err
	}

	var parsed struct {
		Summary string          `json:"summary"`
		Actions []lifeos.Action `json:"actions"`
	}
	if err := json.Unmarshal([]byte(chatResp.Message.Content), &parsed); err != nil {
		return "", nil, err
	}

	return strings.TrimSpace(parsed.Summary), cleanActions(parsed.Actions), nil
}

func cleanActions(raw []lifeos.Action) []lifeos.Action {
	var out []lifeos.Action
	for _, a := range raw {
		kind := strings.ToLower(strings.TrimSpace(a.Kind))
		text := strings.TrimSpace(a.Text)
		if (kind != "task" && kind != "reminder" && kind != "event") || text == "" {
			continue
		}
		if len([]rune(text)) > 300 {
			text = string([]rune(text)[:300])
		}
		var datePtr *string
		if a.Date != nil && validISODate(strings.TrimSpace(*a.Date)) {
			d := strings.TrimSpace(*a.Date)
			datePtr = &d
		}
		timePtr := normalizeHHMM(a.Time)
		endPtr := normalizeHHMM(a.EndTime)
		var locPtr *string
		if a.Location != nil && strings.TrimSpace(*a.Location) != "" {
			l := strings.TrimSpace(*a.Location)
			if len([]rune(l)) > 200 {
				l = string([]rune(l)[:200])
			}
			locPtr = &l
		}
		var confPtr *float64
		if a.Confidence != nil && *a.Confidence >= 0 && *a.Confidence <= 1 {
			c := *a.Confidence
			confPtr = &c
		}
		out = append(out, lifeos.Action{
			Kind:       kind,
			Text:       text,
			Date:       datePtr,
			Time:       timePtr,
			EndTime:    endPtr,
			Location:   locPtr,
			Confidence: confPtr,
		})
	}
	return out
}

func normalizeHHMM(raw *string) *string {
	if raw == nil {
		return nil
	}
	s := strings.TrimSpace(*raw)
	m := plainTimeRE.FindStringSubmatch(s)
	if m == nil || m[0] != s {
		return nil
	}
	padded := m[1] + ":" + m[2]
	if len(m[1]) == 1 {
		padded = "0" + padded
	}
	return &padded
}

func validISODate(s string) bool {
	if len(s) != 10 {
		return false
	}
	t, err := time.Parse("2006-01-02", s)
	return err == nil && t.Format("2006-01-02") == s
}

func inFolderSet(relSlash string, set map[string]bool) bool {
	parts := strings.Split(relSlash, "/")
	for i := 0; i < len(parts)-1; i++ {
		if set[strings.ToLower(parts[i])] {
			return true
		}
	}
	return false
}

func dedupActions(actions []lifeos.Action) []lifeos.Action {
	seen := map[string]bool{}
	var out []lifeos.Action
	for _, a := range actions {
		d := ""
		if a.Date != nil {
			d = *a.Date
		}
		t := ""
		if a.Time != nil {
			t = *a.Time
		}
		key := fmt.Sprintf("%s|%s|%s|%s", a.Kind, strings.ToLower(a.Text), d, t)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	return out
}

func actionKey(relSlash string, a lifeos.Action) string {
	d := ""
	if a.Date != nil {
		d = *a.Date
	}
	t := ""
	if a.Time != nil {
		t = *a.Time
	}
	raw := fmt.Sprintf("%s|%s|%s|%s|%s", relPathNorm(relSlash), a.Kind, strings.ToLower(a.Text), d, t)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])[:16]
}

func relPathNorm(p string) string {
	return filepath.ToSlash(p)
}

func shortBatchHash(relSlash string, batch []lifeos.Action) string {
	b, _ := json.Marshal(batch)
	sum := sha256.Sum256(append([]byte(relSlash+"|"), b...))
	return hex.EncodeToString(sum[:])[:8]
}

func stripFrontmatter(content string) string {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return norm
	}
	rest := norm[4:]
	idx := strings.Index(rest, "\n---\n")
	if idx == -1 {
		return norm
	}
	return rest[idx+5:]
}

func extractTitle(relSlash, content string) string {
	for _, line := range strings.Split(stripFrontmatter(content), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# ") {
			return strings.TrimSpace(t[2:])
		}
	}
	base := filepath.Base(relSlash)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

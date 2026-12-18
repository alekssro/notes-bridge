package notes

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

type WriteRequest struct {
	Title     string   `json:"title"`
	Content   string   `json:"content"`
	Tags      []string `json:"tags"`
	Target    string   `json:"target"` // "daily" | "inbox"
	Source    string   `json:"source"`
	URL       *string  `json:"url"`
	CreatedAt string   `json:"createdAt"`
}

type Writer struct {
	mu       sync.Mutex
	vaultDir string
	dailyDir string
	inboxDir string
	loc      *time.Location
}

func NewWriter(vaultDir, dailyDir, inboxDir string, loc *time.Location) *Writer {
	if loc == nil {
		loc = time.UTC
	}
	return &Writer{
		vaultDir: vaultDir,
		dailyDir: strings.Trim(dailyDir, "/\\"),
		inboxDir: strings.Trim(inboxDir, "/\\"),
		loc:      loc,
	}
}

func (w *Writer) Write(req WriteRequest) (string, error) {
	if strings.TrimSpace(w.vaultDir) == "" {
		return "", fmt.Errorf("VAULT_DIR is not configured")
	}

	content := strings.TrimSpace(req.Content)
	title := strings.TrimSpace(req.Title)
	if content == "" && title == "" {
		return "", fmt.Errorf("content or title is required")
	}
	if content == "" {
		content = title
	}
	if title == "" {
		firstLine := strings.SplitN(content, "\n", 2)[0]
		title = truncateRunes(strings.TrimSpace(firstLine), 80)
	}

	now := parseCreatedAt(req.CreatedAt, w.loc)
	tags := cleanTags(req.Tags)
	target := strings.ToLower(strings.TrimSpace(req.Target))
	if target == "" {
		target = "daily"
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	switch target {
	case "daily":
		return w.appendDaily(now, title, content, tags, req.URL)
	case "inbox":
		return w.writeInbox(now, title, content, tags, req.Source, req.URL)
	default:
		return "", fmt.Errorf("invalid target %q (expected daily or inbox)", req.Target)
	}
}

func (w *Writer) appendDaily(now time.Time, title, content string, tags []string, url *string) (string, error) {
	dateStr := now.Format("2006-01-02")
	timeStr := now.Format("15:04")

	dir := w.vaultDir
	if w.dailyDir != "" {
		dir = filepath.Join(w.vaultDir, w.dailyDir)
	}
	targetPath, err := w.safeJoin(dir, dateStr+".md")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return "", err
	}

	existingBytes, err := os.ReadFile(targetPath)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}

	var sb strings.Builder
	if os.IsNotExist(err) || len(strings.TrimSpace(string(existingBytes))) == 0 {
		sb.WriteString("---\n")
		sb.WriteString(fmt.Sprintf("date: %s\n", dateStr))
		sb.WriteString("tags: [daily]\n")
		sb.WriteString("---\n\n")
		sb.WriteString(fmt.Sprintf("# %s\n\n", dateStr))
	} else {
		sb.Write(existingBytes)
		if !strings.HasSuffix(string(existingBytes), "\n") {
			sb.WriteString("\n")
		}
	}

	// Format bullet cleanly
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var tagSuffix string
	if len(tags) > 0 {
		hashed := make([]string, len(tags))
		for i, t := range tags {
			hashed[i] = "#" + t
		}
		tagSuffix = " " + strings.Join(hashed, " ")
	}
	var urlSuffix string
	if url != nil && strings.TrimSpace(*url) != "" && !strings.Contains(content, strings.TrimSpace(*url)) {
		urlSuffix = " (" + strings.TrimSpace(*url) + ")"
	}

	if len(lines) == 1 {
		body := strings.TrimSpace(lines[0])
		if title != "" && !strings.EqualFold(title, body) && !strings.HasPrefix(body, title) {
			sb.WriteString(fmt.Sprintf("- **%s** — **%s**: %s%s%s\n", timeStr, title, body, urlSuffix, tagSuffix))
		} else {
			sb.WriteString(fmt.Sprintf("- **%s** — %s%s%s\n", timeStr, body, urlSuffix, tagSuffix))
		}
	} else {
		sb.WriteString(fmt.Sprintf("- **%s** — **%s**%s%s\n", timeStr, title, urlSuffix, tagSuffix))
		for _, line := range lines {
			sb.WriteString("  " + strings.TrimRight(line, " \t") + "\n")
		}
	}

	if err := os.WriteFile(targetPath, []byte(sb.String()), 0o644); err != nil {
		return "", err
	}

	rel, err := filepath.Rel(w.vaultDir, targetPath)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func (w *Writer) writeInbox(now time.Time, title, content string, tags []string, source string, url *string) (string, error) {
	dateStr := now.Format("2006-01-02")
	dir := w.vaultDir
	if w.inboxDir != "" {
		dir = filepath.Join(w.vaultDir, w.inboxDir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	slug := Slugify(title, 50)
	base := fmt.Sprintf("%s-%s", dateStr, slug)
	targetPath, err := w.safeJoin(dir, base+".md")
	if err != nil {
		return "", err
	}
	for n := 2; ; n++ {
		if _, statErr := os.Stat(targetPath); os.IsNotExist(statErr) {
			break
		}
		targetPath, err = w.safeJoin(dir, fmt.Sprintf("%s-%d.md", base, n))
		if err != nil {
			return "", err
		}
	}

	if strings.TrimSpace(source) == "" {
		source = "lifeos"
	} else {
		source = strings.ToLower(strings.TrimSpace(source))
	}

	allTags := append([]string{"inbox"}, tags...)
	allTags = cleanTags(allTags)

	var sb strings.Builder
	sb.WriteString("---\n")
	sb.WriteString(fmt.Sprintf("title: %s\n", yamlString(title)))
	sb.WriteString(fmt.Sprintf("created: %s\n", now.Format("2006-01-02T15:04-07:00")))
	sb.WriteString(fmt.Sprintf("source: %s\n", yamlString(source)))
	sb.WriteString("tags: [" + strings.Join(allTags, ", ") + "]\n")
	if url != nil && strings.TrimSpace(*url) != "" {
		sb.WriteString(fmt.Sprintf("url: %s\n", yamlString(strings.TrimSpace(*url))))
	}
	sb.WriteString("---\n\n")
	sb.WriteString(fmt.Sprintf("# %s\n\n", title))
	sb.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		sb.WriteString("\n")
	}

	if err := os.WriteFile(targetPath, []byte(sb.String()), 0o644); err != nil {
		return "", err
	}

	rel, err := filepath.Rel(w.vaultDir, targetPath)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func (w *Writer) safeJoin(dir, name string) (string, error) {
	cleanVault := filepath.Clean(w.vaultDir)
	joined := filepath.Clean(filepath.Join(dir, filepath.Base(name)))
	rel, err := filepath.Rel(cleanVault, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes vault directory")
	}
	return joined, nil
}

func parseCreatedAt(raw string, loc *time.Location) time.Time {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.In(loc)
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.In(loc)
		}
	}
	return time.Now().In(loc)
}

var nonSlugRE = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// Slugify produces a lowercase ASCII slug matching rm-ingest conventions.
func Slugify(text string, maxLen int) string {
	var folded strings.Builder
	for _, r := range text {
		folded.WriteRune(foldLatin(r))
	}
	s := nonSlugRE.ReplaceAllString(folded.String(), "-")
	s = strings.ToLower(strings.Trim(s, "-"))
	if len(s) > maxLen {
		s = strings.Trim(s[:maxLen], "-")
	}
	if s == "" {
		return "nota"
	}
	return s
}

func foldLatin(r rune) rune {
	switch unicode.ToLower(r) {
	case 'á', 'à', 'ä', 'â', 'ã', 'å':
		return 'a'
	case 'é', 'è', 'ë', 'ê':
		return 'e'
	case 'í', 'ì', 'ï', 'î':
		return 'i'
	case 'ó', 'ò', 'ö', 'ô', 'õ':
		return 'o'
	case 'ú', 'ù', 'ü', 'û':
		return 'u'
	case 'ñ':
		return 'n'
	case 'ç':
		return 'c'
	default:
		return r
	}
}

func cleanTags(raw []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range raw {
		cleaned := strings.ToLower(strings.TrimSpace(strings.TrimLeft(t, "#")))
		cleaned = strings.ReplaceAll(cleaned, " ", "-")
		if cleaned == "" || seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		out = append(out, cleaned)
	}
	return out
}

func yamlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

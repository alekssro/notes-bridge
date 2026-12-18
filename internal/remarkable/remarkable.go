package remarkable

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alekssro/notes-bridge/internal/config"
	"github.com/alekssro/notes-bridge/internal/lifeos"
	"github.com/alekssro/notes-bridge/internal/notes"
	"github.com/alekssro/notes-bridge/internal/state"
)

type Notebook struct {
	UUID         string
	Name         string
	Parent       string
	LastModified int64
	Pages        []string
	Path         []string
}

type PageResult struct {
	Title         string          `json:"title"`
	Transcription string          `json:"transcription"`
	Summary       string          `json:"summary"`
	Tags          []string        `json:"tags"`
	Actions       []lifeos.Action `json:"actions"`
}

type SyncResult struct {
	NotebooksChecked int `json:"notebooksChecked"`
	NotesWritten     int `json:"notesWritten"`
	ActionsPosted    int `json:"actionsPosted"`
	PendingFlushed   int `json:"pendingFlushed"`
}

type Ingestor struct {
	mu     sync.Mutex
	cfg    config.Config
	state  *state.State
	client *lifeos.Client
	http   *http.Client
}

func New(cfg config.Config, st *state.State, client *lifeos.Client) *Ingestor {
	timeout := cfg.OllamaTimeout
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	return &Ingestor{
		cfg:    cfg,
		state:  st,
		client: client,
		http:   &http.Client{Timeout: timeout},
	}
}

func (in *Ingestor) Run(ctx context.Context, sourceDir string, dryRun bool) (SyncResult, error) {
	var res SyncResult
	if strings.TrimSpace(in.cfg.VaultDir) == "" && !dryRun {
		return res, fmt.Errorf("VAULT_DIR is not configured")
	}

	in.mu.Lock()
	defer in.mu.Unlock()

	if !dryRun {
		flushed, _ := state.FlushPending(ctx, in.state, in.client)
		res.PendingFlushed = flushed
	}

	src := strings.TrimSpace(sourceDir)
	var failed map[string]bool
	if src == "" {
		if in.cfg.RmHost == "" {
			return res, fmt.Errorf("RM_HOST is not configured")
		}
		src = filepath.Join(in.cfg.StateDir, "xochitl")
		var err error
		failed, err = in.syncFromDevice(ctx, src)
		if err != nil {
			log.Printf("[rm-ingest] device unreachable (sleeping?): %v", err)
			return res, nil
		}
	} else {
		failed = map[string]bool{}
	}

	notebooks, err := ScanNotebooks(src)
	if err != nil {
		return res, err
	}

	now := time.Now().In(in.cfg.Location)
	for _, nb := range notebooks {
		if !InFolder(nb, in.cfg.RmFolder) || failed[nb.UUID] {
			continue
		}
		res.NotebooksChecked++
		wrote, posted, procErr := in.processNotebook(ctx, nb, src, now, dryRun)
		if procErr != nil {
			log.Printf("[rm-ingest] error on %q: %v", nb.Name, procErr)
			continue
		}
		if wrote {
			res.NotesWritten++
		}
		res.ActionsPosted += posted
	}

	return res, nil
}

func ScanNotebooks(src string) ([]Notebook, error) {
	entries, err := os.ReadDir(src)
	if err != nil {
		return nil, err
	}

	meta := map[string]map[string]any{}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".metadata" {
			continue
		}
		stem := strings.TrimSuffix(e.Name(), ".metadata")
		m := readJSONMap(filepath.Join(src, e.Name()))
		if len(m) > 0 {
			meta[stem] = m
		}
	}

	folderPath := func(parent string) []string {
		var rev []string
		seen := map[string]bool{}
		for parent != "" && parent != "trash" && !seen[parent] {
			m, ok := meta[parent]
			if !ok {
				break
			}
			seen[parent] = true
			if vn, _ := m["visibleName"].(string); vn != "" {
				rev = append(rev, vn)
			}
			parent, _ = m["parent"].(string)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	var result []Notebook
	for uuid, m := range meta {
		typ, _ := m["type"].(string)
		deleted, _ := m["deleted"].(bool)
		parent, _ := m["parent"].(string)
		if typ != "DocumentType" || deleted || parent == "trash" {
			continue
		}
		content := readJSONMap(filepath.Join(src, uuid+".content"))
		fileType, _ := content["fileType"].(string)
		if fileType != "" && fileType != "notebook" {
			continue
		}

		name, _ := m["visibleName"].(string)
		if name == "" {
			if len(uuid) >= 8 {
				name = uuid[:8]
			} else {
				name = uuid
			}
		}

		lastMod := parseInt64Any(m["lastModified"])
		result = append(result, Notebook{
			UUID:         uuid,
			Name:         name,
			Parent:       parent,
			LastModified: lastMod,
			Pages:        ExtractPageIDs(content),
			Path:         folderPath(parent),
		})
	}

	sort.Slice(result, func(i, j int) bool {
		return strings.ToLower(result[i].Name) < strings.ToLower(result[j].Name)
	})
	return result, nil
}

func ExtractPageIDs(content map[string]any) []string {
	if cPagesMap, ok := content["cPages"].(map[string]any); ok {
		if rawPages, ok := cPagesMap["pages"].([]any); ok && len(rawPages) > 0 {
			type cPage struct {
				id     string
				idxVal string
				hasIdx bool
			}
			var alive []cPage
			allHaveIdx := true
			for _, item := range rawPages {
				pm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				id, _ := pm["id"].(string)
				if id == "" {
					continue
				}
				if delMap, ok := pm["deleted"].(map[string]any); ok {
					if val, _ := delMap["value"].(float64); val != 0 {
						continue
					}
				} else if delBool, ok := pm["deleted"].(bool); ok && delBool {
					continue
				}
				var idxVal string
				var hasIdx bool
				if idxMap, ok := pm["idx"].(map[string]any); ok {
					if s, ok := idxMap["value"].(string); ok {
						idxVal = s
						hasIdx = true
					}
				}
				if !hasIdx {
					allHaveIdx = false
				}
				alive = append(alive, cPage{id: id, idxVal: idxVal, hasIdx: hasIdx})
			}
			if allHaveIdx {
				sort.SliceStable(alive, func(i, j int) bool {
					return alive[i].idxVal < alive[j].idxVal
				})
			}
			out := make([]string, len(alive))
			for i, p := range alive {
				out[i] = p.id
			}
			return out
		}
	}

	if pages, ok := content["pages"].([]any); ok {
		var out []string
		for _, p := range pages {
			if s, ok := p.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func InFolder(nb Notebook, folder string) bool {
	folder = strings.TrimSpace(folder)
	if folder == "" {
		return true
	}
	for _, p := range nb.Path {
		if strings.EqualFold(strings.TrimSpace(p), folder) {
			return true
		}
	}
	return false
}

func SafeExtractTar(r io.Reader, dest string) (int, error) {
	tr := tar.NewReader(r)
	cleanDest := filepath.Clean(dest)
	count := 0

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return count, nil
		}
		if err != nil {
			return count, err
		}

		name := strings.TrimPrefix(hdr.Name, "./")
		if name == "" || strings.HasPrefix(name, "/") {
			continue
		}
		cleaned := filepath.Clean(name)
		if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || filepath.IsAbs(cleaned) {
			continue
		}
		target := filepath.Join(cleanDest, cleaned)
		rel, relErr := filepath.Rel(cleanDest, target)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return count, err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return count, err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return count, err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return count, copyErr
			}
			if closeErr != nil {
				return count, closeErr
			}
			count++
		}
	}
}

func (in *Ingestor) sshArgs(remote string) []string {
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15"}
	if in.cfg.RmSSHKey != "" {
		args = append(args, "-i", in.cfg.RmSSHKey, "-o", "IdentitiesOnly=yes")
	}
	args = append(args, fmt.Sprintf("%s@%s", in.cfg.RmUser, in.cfg.RmHost), remote)
	return args
}

func (in *Ingestor) remoteTar(ctx context.Context, remoteArgs, dest string) (int, error) {
	remote := fmt.Sprintf("cd '%s' && tar cf - %s", in.cfg.RmXochitlDir, remoteArgs)
	cmd := exec.CommandContext(ctx, in.cfg.RmSSHBin, in.sshArgs(remote)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return 0, err
	}

	n, tarErr := SafeExtractTar(stdout, dest)
	waitErr := cmd.Wait()
	if waitErr != nil && n == 0 {
		return 0, fmt.Errorf("ssh/tar failed (%v): %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	if tarErr != nil && n == 0 {
		return 0, tarErr
	}
	return n, nil
}

func (in *Ingestor) syncFromDevice(ctx context.Context, dest string) (map[string]bool, error) {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}
	log.Printf("[rm-ingest] syncing metadata from %s@%s", in.cfg.RmUser, in.cfg.RmHost)
	if _, err := in.remoteTar(ctx, "*.metadata *.content", dest); err != nil {
		return nil, err
	}

	nbs, err := ScanNotebooks(dest)
	if err != nil {
		return nil, err
	}

	var changed []Notebook
	_ = in.state.WithLock(func(st *state.State) {
		for _, nb := range nbs {
			if InFolder(nb, in.cfg.RmFolder) && st.RmDocs[nb.UUID] != nb.LastModified {
				changed = append(changed, nb)
			}
		}
	})

	log.Printf("[rm-ingest] %d notebook(s) changed", len(changed))
	failed := map[string]bool{}
	for _, nb := range changed {
		if _, err := in.remoteTar(ctx, fmt.Sprintf("'%s'", nb.UUID), dest); err != nil {
			log.Printf("[rm-ingest] skip %q: %v", nb.Name, err)
			failed[nb.UUID] = true
		}
	}
	return failed, nil
}

var svgInkRE = regexp.MustCompile(`<polyline|<text[^>]*>\s*\S`)

func RenderPNG(ctx context.Context, cfg config.Config, rmFile, outPNG string) (bool, error) {
	tmpDir, err := os.MkdirTemp("", "rm-render-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmpDir)

	svgPath := filepath.Join(tmpDir, "page.svg")
	rmcCmd := exec.CommandContext(ctx, cfg.RmcBin, "-t", "svg", "-o", svgPath, rmFile)
	out, err := rmcCmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("rmc failed on %s: %v (%s)", filepath.Base(rmFile), err, strings.TrimSpace(string(out)))
	}

	svgBytes, err := os.ReadFile(svgPath)
	if err != nil {
		return false, err
	}
	if !svgInkRE.Match(svgBytes) {
		return false, nil
	}

	if err := os.MkdirAll(filepath.Dir(outPNG), 0o755); err != nil {
		return false, err
	}

	renderMode := strings.ToLower(strings.TrimSpace(cfg.RenderBin))
	if renderMode == "" || renderMode == "auto" {
		if _, err := exec.LookPath("resvg"); err == nil {
			renderMode = "resvg"
		} else {
			renderMode = "cairosvg"
		}
	}

	if renderMode == "resvg" {
		cmd := exec.CommandContext(ctx, "resvg", "--width", "1404", "--background", "white", svgPath, outPNG)
		if resvgOut, err := cmd.CombinedOutput(); err != nil {
			return false, fmt.Errorf("resvg failed: %v (%s)", err, strings.TrimSpace(string(resvgOut)))
		}
		return true, nil
	}

	pyCmd := exec.CommandContext(
		ctx,
		"python3",
		"-c",
		"import sys, cairosvg; cairosvg.svg2png(url=sys.argv[1], write_to=sys.argv[2], output_width=1404, background_color='white')",
		svgPath,
		outPNG,
	)
	if pyOut, err := pyCmd.CombinedOutput(); err != nil {
		return false, fmt.Errorf("cairosvg failed: %v (%s)", err, strings.TrimSpace(string(pyOut)))
	}
	return true, nil
}

var rmPageSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"title":         map[string]any{"type": "string"},
		"transcription": map[string]any{"type": "string"},
		"summary":       map[string]any{"type": "string"},
		"tags":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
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
	"required": []string{"title", "transcription", "summary", "tags", "actions"},
}

var weekdaysES = []string{"domingo", "lunes", "martes", "miércoles", "jueves", "viernes", "sábado"}

func BuildVisionPrompt(today time.Time) string {
	return fmt.Sprintf(
		"Eres el asistente de notas de una persona que escribe a mano en español.\n"+
			"Te paso la imagen de una página de su libreta.\n"+
			"Hoy es %s %s (YYYY-MM-DD).\n\n"+
			"Devuelve SOLO un JSON con:\n"+
			"- \"title\": título corto de la página (máx. 8 palabras)\n"+
			"- \"transcription\": transcripción fiel del texto, en Markdown\n"+
			"- \"summary\": resumen de 1-3 frases\n"+
			"- \"tags\": 1-5 etiquetas en minúsculas, sin espacios (usa guiones)\n"+
			"- \"actions\": lista de acciones SOLO si la persona las escribió explícitamente "+
			"(p. ej. \"llamar a X\", \"cita dentista jueves 10:00\"). No inventes ninguna. Cada acción: "+
			"\"kind\" = \"task\" (hacer algo), \"reminder\" (recordar algo a una hora) o \"event\" "+
			"(algo que ocurre en una fecha/hora concreta); \"text\"; \"date\" YYYY-MM-DD resolviendo "+
			"fechas relativas desde hoy, o null si no hay fecha clara; \"time\" HH:MM 24h o null; "+
			"\"endTime\" o null; \"location\" o null; \"confidence\" 0-1.\n"+
			"Si la página está vacía o es ilegible devuelve transcription vacía y actions [].",
		weekdaysES[today.Weekday()],
		today.Format("2006-01-02"),
	)
}

func (in *Ingestor) DistillPage(ctx context.Context, pngPath string, today time.Time) (PageResult, error) {
	pngBytes, err := os.ReadFile(pngPath)
	if err != nil {
		return PageResult{}, err
	}

	reqBody := map[string]any{
		"model":   in.cfg.RmVisionModel,
		"stream":  false,
		"format":  rmPageSchema,
		"options": map[string]any{"temperature": 0},
		"messages": []map[string]any{
			{
				"role":    "user",
				"content": BuildVisionPrompt(today),
				"images":  []string{base64.StdEncoding.EncodeToString(pngBytes)},
			},
		},
	}

	raw, err := json.Marshal(reqBody)
	if err != nil {
		return PageResult{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.cfg.OllamaURL+"/api/chat", bytes.NewReader(raw))
	if err != nil {
		return PageResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := in.http.Do(req)
	if err != nil {
		return PageResult{}, err
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PageResult{}, fmt.Errorf("ollama HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var chatResp struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(respBytes, &chatResp); err != nil {
		return PageResult{}, err
	}

	var rawPage PageResult
	if err := json.Unmarshal([]byte(chatResp.Message.Content), &rawPage); err != nil {
		return PageResult{}, fmt.Errorf("vision model returned invalid JSON: %w", err)
	}
	return CleanPage(rawPage), nil
}

var (
	dateRE      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	timeRE      = regexp.MustCompile(`^([01]?\d|2[0-3]):([0-5]\d)$`)
	nonTagRE    = regexp.MustCompile(`[^\w-]`)
)

func CleanPage(p PageResult) PageResult {
	var actions []lifeos.Action
	for _, a := range p.Actions {
		kind := strings.ToLower(strings.TrimSpace(a.Kind))
		text := strings.TrimSpace(a.Text)
		if (kind != "task" && kind != "reminder" && kind != "event") || text == "" {
			continue
		}
		if len([]rune(text)) > 300 {
			text = string([]rune(text)[:300])
		}
		var datePtr *string
		if a.Date != nil && dateRE.MatchString(strings.TrimSpace(*a.Date)) {
			d := strings.TrimSpace(*a.Date)
			if t, err := time.Parse("2006-01-02", d); err == nil && t.Format("2006-01-02") == d {
				datePtr = &d
			}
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
		actions = append(actions, lifeos.Action{
			Kind:       kind,
			Text:       text,
			Date:       datePtr,
			Time:       timePtr,
			EndTime:    endPtr,
			Location:   locPtr,
			Confidence: confPtr,
		})
	}

	var tags []string
	for _, t := range p.Tags {
		cleaned := nonTagRE.ReplaceAllString(strings.ToLower(strings.ReplaceAll(strings.TrimSpace(t), " ", "-")), "")
		if cleaned != "" {
			tags = append(tags, cleaned)
		}
		if len(tags) >= 5 {
			break
		}
	}

	return PageResult{
		Title:         strings.TrimSpace(p.Title),
		Transcription: strings.TrimSpace(p.Transcription),
		Summary:       strings.TrimSpace(p.Summary),
		Tags:          tags,
		Actions:       actions,
	}
}

func MergePages(pages []PageResult) PageResult {
	seenActions := map[string]bool{}
	var actions []lifeos.Action
	var tags []string
	seenTags := map[string]bool{}
	var summaries []string
	var transcriptions []string
	var title string

	for _, p := range pages {
		if title == "" && p.Title != "" {
			title = p.Title
		}
		if p.Summary != "" {
			summaries = append(summaries, p.Summary)
		}
		if p.Transcription != "" {
			transcriptions = append(transcriptions, p.Transcription)
		}
		for _, t := range p.Tags {
			if !seenTags[t] && len(tags) < 8 {
				seenTags[t] = true
				tags = append(tags, t)
			}
		}
		for _, a := range p.Actions {
			d, tm := "", ""
			if a.Date != nil {
				d = *a.Date
			}
			if a.Time != nil {
				tm = *a.Time
			}
			k := fmt.Sprintf("%s|%s|%s|%s", a.Kind, strings.ToLower(a.Text), d, tm)
			if !seenActions[k] {
				seenActions[k] = true
				actions = append(actions, a)
			}
		}
	}

	return PageResult{
		Title:         title,
		Summary:       strings.Join(summaries, " "),
		Transcription: strings.Join(transcriptions, "\n\n---\n\n"),
		Tags:          tags,
		Actions:       actions,
	}
}

func WriteNote(cfg config.Config, nb Notebook, merged PageResult, imageNames []string, sourceID string, now time.Time) (string, error) {
	subdir := cfg.RmNotesSubdir
	if subdir == "" {
		subdir = "Journal-RM"
	}
	folder := filepath.Join(cfg.VaultDir, subdir)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}

	title := merged.Title
	if title == "" {
		title = nb.Name
	}

	base := fmt.Sprintf("%s-%s", now.Format("2006-01-02"), notes.Slugify(title, 50))
	outPath := filepath.Join(folder, base+".md")
	for n := 2; ; n++ {
		if _, err := os.Stat(outPath); os.IsNotExist(err) {
			break
		}
		outPath = filepath.Join(folder, fmt.Sprintf("%s-%d.md", base, n))
	}

	allTags := append([]string{"journal-rm"}, merged.Tags...)
	var sb strings.Builder
	sb.WriteString("---\n")
	sb.WriteString(fmt.Sprintf("title: %s\n", yamlStr(title)))
	sb.WriteString(fmt.Sprintf("created: %s\n", now.Format("2006-01-02T15:04-07:00")))
	sb.WriteString("source: remarkable\n")
	sb.WriteString(fmt.Sprintf("notebook: %s\n", yamlStr(nb.Name)))
	sb.WriteString(fmt.Sprintf("source_id: %s\n", sourceID))
	sb.WriteString("tags: [" + strings.Join(allTags, ", ") + "]\n")
	sb.WriteString(fmt.Sprintf("actions: %d\n", len(merged.Actions)))
	sb.WriteString("---\n\n")
	sb.WriteString(fmt.Sprintf("# %s\n\n", title))

	if merged.Summary != "" {
		sb.WriteString("## Resumen\n\n" + merged.Summary + "\n\n")
	}
	if len(merged.Actions) > 0 {
		sb.WriteString("## Acciones propuestas\n\n_Enviadas a la bandeja «Needs Review» de Life OS; allí se aceptan o descartan._\n\n")
		for _, a := range merged.Actions {
			sb.WriteString(formatActionLine(a) + "\n")
		}
		sb.WriteString("\n")
	}
	if merged.Transcription != "" {
		sb.WriteString("## Transcripción\n\n" + merged.Transcription + "\n\n")
	}
	sb.WriteString("## Original\n\n")
	for _, img := range imageNames {
		sb.WriteString(fmt.Sprintf("![[assets/%s]]\n", img))
	}

	if err := os.WriteFile(outPath, []byte(sb.String()), 0o644); err != nil {
		return "", err
	}
	return outPath, nil
}

func (in *Ingestor) processNotebook(ctx context.Context, nb Notebook, src string, now time.Time, dryRun bool) (bool, int, error) {
	type pageTodo struct {
		pageID string
		rmPath string
		sha    string
	}
	var todo []pageTodo

	for _, pageID := range nb.Pages {
		rmPath := filepath.Join(src, nb.UUID, pageID+".rm")
		sha, err := sha256File(rmPath)
		if err != nil {
			continue
		}
		var prev string
		_ = in.state.WithLock(func(st *state.State) {
			prev = st.RmPages[nb.UUID+"/"+pageID]
		})
		if prev != sha {
			todo = append(todo, pageTodo{pageID: pageID, rmPath: rmPath, sha: sha})
		}
	}

	if len(todo) == 0 {
		if !dryRun {
			_ = in.state.WithLock(func(st *state.State) {
				st.RmDocs[nb.UUID] = nb.LastModified
			})
		}
		return false, 0, nil
	}

	log.Printf("[rm-ingest] %q: %d new/changed page(s)", nb.Name, len(todo))
	tmpDir, err := os.MkdirTemp("", "rm-nb-*")
	if err != nil {
		return false, 0, err
	}
	defer os.RemoveAll(tmpDir)

	var results []PageResult
	var images []struct {
		path string
		sha  string
	}
	var processed []struct {
		key string
		sha string
	}

	for _, item := range todo {
		pngPath := filepath.Join(tmpDir, item.pageID+".png")
		hasInk, err := RenderPNG(ctx, in.cfg, item.rmPath, pngPath)
		if err != nil {
			return false, 0, err
		}
		processed = append(processed, struct {
			key string
			sha string
		}{key: nb.UUID + "/" + item.pageID, sha: item.sha})

		if !hasInk {
			continue
		}

		res, err := in.DistillPage(ctx, pngPath, now)
		if err != nil {
			return false, 0, err
		}
		results = append(results, res)
		keepPath := filepath.Join(tmpDir, "keep-"+item.pageID+".png")
		if copyErr := copyFile(pngPath, keepPath); copyErr != nil {
			return false, 0, copyErr
		}
		images = append(images, struct {
			path string
			sha  string
		}{path: keepPath, sha: item.sha})
	}

	wrote := false
	posted := 0
	if len(results) > 0 {
		merged := MergePages(results)
		var shaJoin strings.Builder
		for _, p := range processed {
			shaJoin.WriteString(p.sha)
		}
		sum := sha256.Sum256([]byte(shaJoin.String()))
		prefix := nb.UUID
		if len(prefix) > 8 {
			prefix = prefix[:8]
		}
		sourceID := "rm-" + prefix + "-" + hex.EncodeToString(sum[:])[:10]

		if dryRun {
			return false, 0, nil
		}

		assetsDir := filepath.Join(in.cfg.VaultDir, in.cfg.RmNotesSubdir, "assets")
		if err := os.MkdirAll(assetsDir, 0o755); err != nil {
			return false, 0, err
		}

		var imageNames []string
		for _, img := range images {
			name := fmt.Sprintf("%s-%s.png", prefix, img.sha[:8])
			if err := copyFile(img.path, filepath.Join(assetsDir, name)); err != nil {
				return false, 0, err
			}
			imageNames = append(imageNames, name)
		}

		notePath, err := WriteNote(in.cfg, nb, merged, imageNames, sourceID, now)
		if err != nil {
			return false, 0, err
		}
		wrote = true
		rel, _ := filepath.Rel(in.cfg.VaultDir, notePath)
		log.Printf("[rm-ingest] wrote %s", filepath.ToSlash(rel))

		if len(merged.Actions) > 0 && in.client != nil && in.client.Configured() {
			title := merged.Title
			if title == "" {
				title = nb.Name
			}
			payload := lifeos.IngestPayload{
				SourceID: sourceID,
				Title:    title,
				Summary:  merged.Summary,
				NotePath: filepath.ToSlash(rel),
				Origin:   "REMARKABLE",
				Actions:  merged.Actions,
			}
			if _, err := in.client.IngestNotes(ctx, payload); err != nil {
				log.Printf("[rm-ingest] Life OS post failed (%s), queued pending: %v", sourceID, err)
				_ = in.state.EnqueuePending(payload)
			} else {
				posted = len(merged.Actions)
			}
		}
	}

	if !dryRun {
		_ = in.state.WithLock(func(st *state.State) {
			for _, p := range processed {
				st.RmPages[p.key] = p.sha
			}
			st.RmDocs[nb.UUID] = nb.LastModified
		})
	}
	return wrote, posted, nil
}

func formatActionLine(a lifeos.Action) string {
	icon := "☐"
	switch a.Kind {
	case "reminder":
		icon = "⏰"
	case "event":
		icon = "📅"
	}
	var when []string
	if a.Date != nil && *a.Date != "" {
		when = append(when, *a.Date)
	}
	if a.Time != nil && *a.Time != "" {
		when = append(when, *a.Time)
	}
	line := fmt.Sprintf("- %s %s", icon, a.Text)
	if len(when) > 0 {
		line += " (" + strings.Join(when, " ") + ")"
	}
	if a.Location != nil && *a.Location != "" {
		line += " @ " + *a.Location
	}
	return line
}

func normalizeHHMM(raw *string) *string {
	if raw == nil {
		return nil
	}
	s := strings.TrimSpace(*raw)
	m := timeRE.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	h, _ := strconv.Atoi(m[1])
	res := fmt.Sprintf("%02d:%s", h, m[2])
	return &res
}

func readJSONMap(path string) map[string]any {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}

func parseInt64Any(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	default:
		return 0
	}
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func yamlStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

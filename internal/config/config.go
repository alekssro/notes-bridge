package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

type Config struct {
	ListenAddr        string
	VaultDir          string
	DailyDir          string
	InboxDir          string
	RmNotesSubdir     string
	NotesBridgeToken  string
	LifeOSURL         string
	LifeOSAPIKey      string
	OllamaURL         string
	OllamaTextModel   string
	RmVisionModel     string
	OllamaTimeout     time.Duration
	VaultScanInterval time.Duration
	AIFolders         []string
	ExcludeFolders    []string
	ScanAllCheckboxes bool
	RmHost            string
	RmUser            string
	RmSSHKey          string
	RmSSHBin          string
	RmXochitlDir      string
	RmFolder          string
	RmSyncInterval    time.Duration
	RmcBin            string
	RenderBin         string
	StateDir          string
	TZ                string
	Location          *time.Location
}

func Load() Config {
	home, _ := os.UserHomeDir()
	defaultStateDir := filepath.Join(home, ".cache", "notes-bridge")
	if _, err := os.Stat("/data"); err == nil {
		defaultStateDir = "/data"
	}

	tz := envOr("TZ", "Europe/Madrid")
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}

	rmHost := strings.TrimSpace(os.Getenv("RM_HOST"))
	defaultRmInterval := time.Duration(0)
	if rmHost != "" {
		defaultRmInterval = time.Hour
	}

	ollamaURL := "http://localhost:11434"
	if v, ok := os.LookupEnv("OLLAMA_URL"); ok {
		ollamaURL = strings.TrimRight(strings.TrimSpace(v), "/")
	}

	return Config{
		ListenAddr:        envOr("LISTEN_ADDR", ":8080"),
		VaultDir:          expandPath(os.Getenv("VAULT_DIR")),
		DailyDir:          envOr("DAILY_DIR", "Daily"),
		InboxDir:          envOr("INBOX_DIR", "Inbox"),
		RmNotesSubdir:     envOr("RM_NOTES_SUBDIR", "Journal-RM"),
		NotesBridgeToken:  strings.TrimSpace(os.Getenv("NOTES_BRIDGE_TOKEN")),
		LifeOSURL:         strings.TrimRight(strings.TrimSpace(os.Getenv("LIFEOS_URL")), "/"),
		LifeOSAPIKey:      strings.TrimSpace(os.Getenv("LIFEOS_API_KEY")),
		OllamaURL:         ollamaURL,
		OllamaTextModel:   envOr("OLLAMA_TEXT_MODEL", "gemma4:e4b"),
		RmVisionModel:     envOr("RM_VISION_MODEL", "gemma4:e4b"),
		OllamaTimeout:     parseDurationEnv("OLLAMA_TIMEOUT", 300*time.Second),
		VaultScanInterval: parseDurationEnv("VAULT_SCAN_INTERVAL", 2*time.Minute),
		AIFolders:         parseCSV(envOr("AI_FOLDERS", "Inbox,Meetings,Daily")),
		ExcludeFolders:    parseCSV(envOr("EXCLUDE_FOLDERS", ".obsidian,.trash,Journal-RM,assets")),
		ScanAllCheckboxes: parseBoolEnv("SCAN_ALL_CHECKBOXES", true),
		RmHost:            rmHost,
		RmUser:            envOr("RM_USER", "root"),
		RmSSHKey:          expandPath(os.Getenv("RM_SSH_KEY")),
		RmSSHBin:          envOr("RM_SSH_BIN", "ssh"),
		RmXochitlDir:      envOr("RM_XOCHITL_DIR", "/home/root/.local/share/remarkable/xochitl"),
		RmFolder:          strings.TrimSpace(os.Getenv("RM_FOLDER")),
		RmSyncInterval:    parseDurationEnv("RM_SYNC_INTERVAL", defaultRmInterval),
		RmcBin:            envOr("RMC_BIN", "rmc"),
		RenderBin:         envOr("RENDER_BIN", "auto"),
		StateDir:          expandPath(envOr("STATE_DIR", defaultStateDir)),
		TZ:                tz,
		Location:          loc,
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseDurationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if d, err := time.ParseDuration(raw); err == nil {
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		return time.Duration(secs) * time.Second
	}
	return fallback
}

func parseBoolEnv(key string, fallback bool) bool {
	raw := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if raw == "" {
		return fallback
	}
	return raw == "true" || raw == "1" || raw == "yes"
}

func expandPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

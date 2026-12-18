# notes-bridge

Companion Go service (`go 1.27`, zero external Go dependencies) connecting an Obsidian vault and reMarkable tablet to **Life OS**.

## Architecture

```text
Life OS (POST /notes) ─────────▶ $DAILY_DIR/<YYYY-MM-DD>.md  or  $INBOX_DIR/<YYYY-MM-DD>-<slug>.md
                                        ▲
                                        │  Obsidian Sync / PVC (/vault)
                                        ▼
Obsidian Vault Scanner ──(markers + Ollama AI)──▶ Life OS (POST /api/ingest/notes)
reMarkable (.rm via SSH + rmc + Ollama vision) ──▶ $RM_NOTES_SUBDIR/ + Life OS Inbox
```

- **Write path (`Life OS → Obsidian`)**: `POST /notes` appends timestamped entries to `Daily/YYYY-MM-DD.md` (`target: "daily"`) or creates new notes in `Inbox/YYYY-MM-DD-<slug>.md` (`target: "inbox"`).
- **Read path (`Obsidian → Life OS`)**: Scans markdown files on `VAULT_SCAN_INTERVAL`:
  - Deterministically extracts unchecked checkboxes (`- [ ]`, `* [ ]`) and `#task` / `#todo` / `#action` / `#event` / `#reminder` markers across the vault.
  - Runs local Ollama extraction on `AI_FOLDERS` (`Inbox`, `Meetings`, `Daily`).
  - Tracks every extracted action by hash (`state.json`) so editing a note never duplicates actions in Life OS **Needs Review**.
- **reMarkable ingest**: Go port of `rm_ingest.py` (`SSH + tar` → `rmc` → PNG via `resvg`/`cairosvg` → Ollama vision → `Journal-RM/` + Life OS Inbox), with `pending` retry queue when Life OS is offline.

## HTTP API

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /health` | None | Liveness / readiness probe (`{"ok":true}`) |
| `POST /notes` | Bearer `NOTES_BRIDGE_TOKEN` | Write a Daily or Inbox note into Obsidian |
| `POST /scan` | Bearer `NOTES_BRIDGE_TOKEN` | Trigger an immediate vault scan |
| `POST /sync/remarkable` | Bearer `NOTES_BRIDGE_TOKEN` | Trigger an immediate reMarkable sync |

## Environment Variables

| Variable | Default | Meaning |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | HTTP listen address |
| `VAULT_DIR` | **required** | Path to Obsidian vault root |
| `DAILY_DIR` | `Daily` | Daily notes folder inside vault |
| `INBOX_DIR` | `Inbox` | Inbox notes folder inside vault |
| `RM_NOTES_SUBDIR` | `Journal-RM` | Output folder for reMarkable notes |
| `NOTES_BRIDGE_TOKEN` | – | Bearer token protecting write/sync endpoints |
| `LIFEOS_URL` / `LIFEOS_API_KEY` | – | Life OS base URL and `API_SECRET_KEY` |
| `OLLAMA_URL` | `http://localhost:11434` | Local Ollama endpoint |
| `OLLAMA_TEXT_MODEL` / `RM_VISION_MODEL` | `gemma4:e4b` | Models used for text & vision extraction |
| `VAULT_SCAN_INTERVAL` | `2m` | Background vault scan period (`0` disables) |
| `AI_FOLDERS` | `Inbox,Meetings,Daily` | Folders scanned with Ollama |
| `EXCLUDE_FOLDERS` | `.obsidian,.trash,Journal-RM,assets` | Folders skipped by scanner |
| `SCAN_ALL_CHECKBOXES` | `true` | Extract `- [ ]` checkboxes across vault |
| `RM_HOST` / `RM_USER` / `RM_SSH_KEY` | – / `root` / – | reMarkable SSH settings |
| `RM_SYNC_INTERVAL` | `1h` if `RM_HOST` set | Background reMarkable ingest interval |
| `STATE_DIR` | `/data` or `~/.cache/notes-bridge` | Persistent `state.json` & reMarkable cache |
| `TZ` | `Europe/Madrid` | Timezone for dates and daily notes |

## Local Testing with Docker

```bash
docker run --rm -v "$PWD:/src" -w /src golang:1.27-alpine \
  sh -c "go vet ./... && go test -v ./... && CGO_ENABLED=0 go build -o /tmp/notes-bridge ./cmd/notes-bridge"
```

One-shot CLI modes:

```bash
notes-bridge --once-scan
notes-bridge --once-remarkable --rm-source-dir /path/to/xochitl --dry-run
```

## Integration Testing (Life OS + notes-bridge)

`docker-compose.integration.yml` spins up PostgreSQL 16, `notes-bridge`, and Life OS (`../dashboard`, override with `LIFEOS_DIR=/path/to/dashboard`) wired together on a private bridge network:

```bash
# Automated end-to-end smoke test (write Daily, write Inbox, vault scan -> Needs Review, idempotency)
./scripts/test-integration.sh

# Or run interactively to test manually against http://localhost:3000 and http://localhost:8080
docker compose -f docker-compose.integration.yml up --build
```

## Kubernetes Deployment

See [k8s/](k8s/) for `ConfigMap`, `Secret`, `PVC`, `Deployment` (including an optional Obsidian Sync sidecar sharing `/vault`), and `Service` (`http://notes-bridge.notes.svc.cluster.local:8080`). Point Life OS `NOTES_BRIDGE_URL` to that service URL.

## Releases & Semantic Versioning

The release version lives in `VERSION` (`MAJOR.MINOR.PATCH`). Merging a bump to `VERSION` on `main` (or pushing a `v*` tag) triggers `.github/workflows/release.yml` to create the GitHub Release and publish multi-tag GHCR images (`0.1.0`, `v0.1.0`, `0.1`, `0`, `latest`).

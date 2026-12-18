#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="$ROOT_DIR/docker-compose.integration.yml"
PROJECT_NAME="${COMPOSE_PROJECT_NAME:-notes-bridge-int}"

export LIFEOS_PORT="${LIFEOS_PORT:-3099}"
export NOTES_BRIDGE_PORT="${NOTES_BRIDGE_PORT:-8099}"
export LIFEOS_DIR="${LIFEOS_DIR:-$(cd "$ROOT_DIR/../dashboard" && pwd)}"

TOKEN="integration_secret"
LIFEOS_BASE="http://localhost:${LIFEOS_PORT}"
BRIDGE_BASE="http://localhost:${NOTES_BRIDGE_PORT}"

dc() {
  docker compose -p "$PROJECT_NAME" -f "$COMPOSE_FILE" "$@"
}

cleanup() {
  echo "[integration] cleaning up containers and volumes..."
  dc down -v --remove-orphans >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "[integration] starting Postgres, notes-bridge, and Life OS..."
dc up -d --build --wait

echo "[integration] 1/4 testing write path: Life OS -> notes-bridge -> Daily note"
DAILY_RESP=$(curl -fsS -X POST "${LIFEOS_BASE}/api/capture" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer ${TOKEN}" \
  -d '{"text":"nota: probar docker compose integration #homelab"}')

DAILY_PATH=$(python3 -c '
import json, sys
d = json.loads(sys.argv[1])
assert d.get("routedTo") == "NOTE", f"expected routedTo=NOTE, got {d}"
p = d.get("path", "")
assert p.startswith("Daily/"), f"expected Daily/ path, got {p}"
print(p)
' "$DAILY_RESP")

DAILY_CONTENT=$(dc exec -T notes-bridge cat "/vault/${DAILY_PATH}")
python3 -c '
import sys
content = sys.argv[1]
assert "probar docker compose integration" in content, f"missing note text in Daily note: {content}"
' "$DAILY_CONTENT"
echo "  ok: wrote ${DAILY_PATH}"

echo "[integration] 2/4 testing write path: Life OS -> notes-bridge -> Inbox note"
INBOX_RESP=$(curl -fsS -X POST "${LIFEOS_BASE}/api/capture" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer ${TOKEN}" \
  -d '{"text":"Notas de prueba en inbox","targetType":"NOTE","details":{"title":"Prueba Inbox","noteTarget":"inbox","tags":"test"}}')

INBOX_PATH=$(python3 -c '
import json, sys
d = json.loads(sys.argv[1])
assert d.get("routedTo") == "NOTE", f"expected routedTo=NOTE, got {d}"
p = d.get("path", "")
assert p.startswith("Inbox/"), f"expected Inbox/ path, got {p}"
print(p)
' "$INBOX_RESP")

INBOX_CONTENT=$(dc exec -T notes-bridge cat "/vault/${INBOX_PATH}")
python3 -c '
import sys
content = sys.argv[1]
assert "title: \"Prueba Inbox\"" in content, f"missing frontmatter title in Inbox note: {content}"
assert "Notas de prueba en inbox" in content, f"missing body in Inbox note: {content}"
' "$INBOX_CONTENT"
echo "  ok: wrote ${INBOX_PATH}"

echo "[integration] 3/4 testing read path: Obsidian vault -> notes-bridge -> Life OS Needs Review"
dc exec -T notes-bridge sh -c 'mkdir -p /vault/Meetings && cat << "EOF" > /vault/Meetings/docker-test.md
# Docker Integration Meeting

- [ ] Pedir presupuesto Docker 📅 2026-12-28
Dentista 2026-12-29 17:00 #event
EOF'

SCAN_RESP=$(curl -fsS -X POST "${BRIDGE_BASE}/scan" \
  -H "Authorization: Bearer ${TOKEN}")

python3 -c '
import json, sys
d = json.loads(sys.argv[1])
assert d.get("ok") is True, f"scan not ok: {d}"
posted = d.get("result", {}).get("actionsPosted")
assert posted == 2, f"expected actionsPosted=2, got {d}"
' "$SCAN_RESP"

INBOX_ITEMS=$(curl -fsS "${LIFEOS_BASE}/api/inbox")
python3 -c '
import json, sys
items = json.loads(sys.argv[1])
titles = {i.get("title"): i for i in items}
assert "Pedir presupuesto Docker" in titles, f"missing task in Needs Review: {list(titles.keys())}"
assert "Dentista 2026-12-29 17:00" in titles, f"missing event in Needs Review: {list(titles.keys())}"
assert titles["Pedir presupuesto Docker"].get("suggestedType") == "TASK"
assert titles["Dentista 2026-12-29 17:00"].get("suggestedType") == "EVENT"
' "$INBOX_ITEMS"
echo "  ok: vault markers landed in Needs Review"

echo "[integration] 4/4 testing scan idempotency after unrelated note edit"
dc exec -T notes-bridge sh -c 'printf "\nLinea informativa sin acciones.\n" >> /vault/Meetings/docker-test.md'

SCAN2_RESP=$(curl -fsS -X POST "${BRIDGE_BASE}/scan" \
  -H "Authorization: Bearer ${TOKEN}")

python3 -c '
import json, sys
d = json.loads(sys.argv[1])
posted = d.get("result", {}).get("actionsPosted")
assert posted == 0, f"expected actionsPosted=0 on unrelated edit, got {d}"
' "$SCAN2_RESP"
echo "  ok: idempotent re-scan skipped already-sent actions"

echo "[integration] ALL 4 CHECKS PASSED"

#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TXLAND="$ROOT/dist/txland"
COURIER="$ROOT/dist/txland-courier"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"; [ -n "${SRV_PID:-}" ] && kill "$SRV_PID" 2>/dev/null || true' EXIT

DB="$TMP/txland.db"
PORT_FILE="$TMP/port"
LOG_FILE="$TMP/requests.jsonl"

python3 - "$PORT_FILE" "$LOG_FILE" <<'PY' &
import http.server, json, sys
port_file, log_file = sys.argv[1], sys.argv[2]
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length).decode("utf-8")
        with open(log_file, "a", encoding="utf-8") as f:
            f.write(json.dumps({
                "path": self.path,
                "idempotency_key": self.headers.get("Idempotency-Key"),
                "has_bearer": self.headers.get("Authorization", "").startswith("Bearer "),
                "body": body,
            }) + "\n")
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"{\"ok\":true}")
    def log_message(self, *args): pass
srv = http.server.HTTPServer(("127.0.0.1", 0), H)
with open(port_file, "w") as f:
    f.write(str(srv.server_address[1]))
srv.serve_forever()
PY
SRV_PID=$!

for _ in $(seq 1 50); do
  [ -s "$PORT_FILE" ] && break
  sleep 0.05
done
PORT="$(cat "$PORT_FILE")"
TARGET="http://127.0.0.1:${PORT}/charge"

echo "=== 1. Three-agent swarm via MCP stdio (budget=100) ==="
printf "%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n" \
  "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-03-26\",\"capabilities\":{},\"clientInfo\":{\"name\":\"swarm-demo\",\"version\":\"1.0\"}}}" \
  "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}" \
  "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_fork\",\"arguments\":{\"name\":\"agent-a\",\"secret_ref\":\"{{SECRET_STRIPE_A}}\"}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_fork\",\"arguments\":{\"name\":\"agent-b\",\"secret_ref\":\"{{SECRET_STRIPE_B}}\"}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":4,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_fork\",\"arguments\":{\"name\":\"agent-c\",\"secret_ref\":\"{{SECRET_STRIPE_C}}\"}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":5,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_kv_set\",\"arguments\":{\"branch_id\":1,\"key\":\"account:1\",\"value\":\"bal=40\"}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":6,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_stage_outbox\",\"arguments\":{\"branch_id\":1,\"idempotency_key\":\"demo-a-1\",\"method\":\"POST\",\"target_url\":\"${TARGET}\",\"secret_ref\":\"{{SECRET_STRIPE_A}}\",\"payload_json\":\"{\\\"amt\\\":60}\",\"cost\":60}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_kv_set\",\"arguments\":{\"branch_id\":2,\"key\":\"account:1\",\"value\":\"bal=60\"}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":8,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_stage_outbox\",\"arguments\":{\"branch_id\":2,\"idempotency_key\":\"demo-b-1\",\"method\":\"POST\",\"target_url\":\"${TARGET}\",\"secret_ref\":\"{{SECRET_STRIPE_B}}\",\"payload_json\":\"{\\\"amt\\\":40}\",\"cost\":40}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_stage_outbox\",\"arguments\":{\"branch_id\":3,\"idempotency_key\":\"demo-c-1\",\"method\":\"POST\",\"target_url\":\"${TARGET}\",\"secret_ref\":\"{{SECRET_STRIPE_C}}\",\"payload_json\":\"{\\\"amt\\\":10}\",\"cost\":10}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":10,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_commit\",\"arguments\":{\"branch_id\":1}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":11,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_diff\",\"arguments\":{\"branch_id\":2}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":12,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_commit\",\"arguments\":{\"branch_id\":2}}}" \
  | "$TXLAND" --db "$DB" --budget 100 | tail -n 3

echo "=== 2. Roll back conflicted agent-b and commit agent-c ==="
"$TXLAND" --db "$DB" rollback 2
printf "%s\n%s\n%s\n%s\n" \
  "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-03-26\",\"capabilities\":{},\"clientInfo\":{\"name\":\"swarm-demo\",\"version\":\"1.0\"}}}" \
  "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}" \
  "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_stage_outbox\",\"arguments\":{\"branch_id\":3,\"idempotency_key\":\"demo-c-1\",\"method\":\"POST\",\"target_url\":\"${TARGET}\",\"secret_ref\":\"{{SECRET_STRIPE_C}}\",\"payload_json\":\"{\\\"amt\\\":10}\",\"cost\":10}}}" \
  "{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"tools/call\",\"params\":{\"name\":\"txland_commit\",\"arguments\":{\"branch_id\":3}}}" \
  | "$TXLAND" --db "$DB" --budget 100 | tail -n 1

echo "=== 3. External Go courier delivery (zero secrets in SQLite) ==="
export TXLAND_VAULT_JSON='{"{{SECRET_STRIPE_A}}":"sk_demo_secret_AAA","{{SECRET_STRIPE_B}}":"sk_demo_secret_BBB","{{SECRET_STRIPE_C}}":"sk_demo_secret_CCC"}'
"$COURIER" --txland-bin "$TXLAND" --db "$DB" --allow-insecure-http --dry-run
"$COURIER" --txland-bin "$TXLAND" --db "$DB" --allow-insecure-http

echo "=== 4. Status, audit verification, and zero-secret DB proof ==="
"$TXLAND" --db "$DB" status
"$TXLAND" --db "$DB" audit-verify
python3 - "$DB" "$LOG_FILE" <<'PY'
import pathlib, sys
db_bytes = pathlib.Path(sys.argv[1]).read_bytes()
for s in (b"sk_demo_secret_AAA", b"sk_demo_secret_BBB", b"sk_demo_secret_CCC"):
    assert s not in db_bytes, f"secret leaked into SQLite: {s!r}"
reqs = pathlib.Path(sys.argv[2]).read_text().strip().splitlines()
assert len(reqs) == 2, f"expected 2 delivered HTTP requests, got {len(reqs)}"
print(f"OK: {len(reqs)} HTTP requests delivered, 0 raw secret bytes in SQLite.")
PY

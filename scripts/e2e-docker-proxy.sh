#!/usr/bin/env bash
set -euo pipefail

# End-to-end Docker smoke test for Tambo:
#   curl -> Tambo container -> Docker-label-discovered echo backend container
#
# Requirements:
#   - docker CLI with access to a local Docker daemon
#   - curl
#   - python3 on the host for response assertions
#
# Optional env vars:
#   TAMBO_E2E_HOST_PORT=18080
#   TAMBO_E2E_TOKEN=e2e-secret
#   TAMBO_E2E_MODEL=e2e-model
#   TAMBO_E2E_ALIAS=openai/gpt-5
#   TAMBO_E2E_DOCKER_BIN=docker
#   TAMBO_E2E_DOCKER_HOST=tcp://docker.example:2375
#   TAMBO_E2E_TAMBO_DOCKER_HOST=tcp://172.17.0.1:2375
#   TAMBO_E2E_HOST_BIND_ADDR=0.0.0.0
#   TAMBO_E2E_CURL_BASE_URL=http://127.0.0.1:18080
#   TAMBO_E2E_KEEP=1        # keep containers/network/tmpdir for debugging
#   TAMBO_E2E_VERBOSE=1     # print more Docker logs

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HOST_PORT="${TAMBO_E2E_HOST_PORT:-18080}"
TOKEN="${TAMBO_E2E_TOKEN:-e2e-secret}"
MODEL="${TAMBO_E2E_MODEL:-e2e-model}"
ALIAS="${TAMBO_E2E_ALIAS:-openai/gpt-5}"
PREFIXED_ALIAS="tambo/$ALIAS"
NETWORK="tambo-e2e-net"
TAMBO_CONTAINER="tambo-e2e-router"
BACKEND_CONTAINER="tambo-e2e-listener"
TAMBO_IMAGE="tambo:e2e"
BACKEND_IMAGE="tambo-e2e-listener:latest"
TMPDIR="$(mktemp -d "${TMPDIR:-/tmp}/tambo-e2e.XXXXXX")"
RESPONSE_FILE="$TMPDIR/response.json"
REQUEST_FILE="$TMPDIR/request.json"
DOCKER_BIN="${TAMBO_E2E_DOCKER_BIN:-docker}"
DOCKER_HOST_FOR_CLI="${TAMBO_E2E_DOCKER_HOST:-${DOCKER_HOST:-}}"
TAMBO_DOCKER_ENDPOINT="${TAMBO_E2E_TAMBO_DOCKER_HOST:-}"
DOCKER_RUN_DOCKER_ARGS=()

log() { printf '[tambo-e2e] %s\n' "$*"; }
fail() {
  printf '[tambo-e2e] ERROR: %s\n' "$*" >&2
  if [[ "${TAMBO_E2E_VERBOSE:-}" == "1" ]]; then
    "$DOCKER_BIN" logs "$TAMBO_CONTAINER" >&2 2>/dev/null || true
    "$DOCKER_BIN" logs "$BACKEND_CONTAINER" >&2 2>/dev/null || true
  fi
  exit 1
}

cleanup() {
  status=$?
  if [[ "${TAMBO_E2E_KEEP:-}" == "1" ]]; then
    log "keeping resources for debugging: $TAMBO_CONTAINER $BACKEND_CONTAINER $NETWORK $TMPDIR"
    exit "$status"
  fi
  "$DOCKER_BIN" rm -f "$TAMBO_CONTAINER" "$BACKEND_CONTAINER" >/dev/null 2>&1 || true
  "$DOCKER_BIN" network rm "$NETWORK" >/dev/null 2>&1 || true
  rm -rf "$TMPDIR"
  exit "$status"
}
trap cleanup EXIT

command -v "$DOCKER_BIN" >/dev/null 2>&1 || fail "docker CLI is required; set TAMBO_E2E_DOCKER_BIN if it is not named docker"
command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v python3 >/dev/null 2>&1 || fail "python3 is required"

if [[ -n "$DOCKER_HOST_FOR_CLI" ]]; then
  export DOCKER_HOST="$DOCKER_HOST_FOR_CLI"
fi
"$DOCKER_BIN" info >/dev/null 2>&1 || fail "docker daemon is not reachable"

if [[ -z "$TAMBO_DOCKER_ENDPOINT" ]]; then
  if [[ -n "$DOCKER_HOST_FOR_CLI" ]]; then
    TAMBO_DOCKER_ENDPOINT="$DOCKER_HOST_FOR_CLI"
  else
    TAMBO_DOCKER_ENDPOINT="unix:///var/run/docker.sock"
  fi
fi

case "$TAMBO_DOCKER_ENDPOINT" in
  unix://*)
    socket_path="${TAMBO_DOCKER_ENDPOINT#unix://}"
    [[ -S "$socket_path" ]] || fail "Docker socket $socket_path does not exist; set TAMBO_E2E_TAMBO_DOCKER_HOST for non-local Docker daemons"
    DOCKER_RUN_DOCKER_ARGS=(-v "$socket_path:$socket_path:ro")
    ;;
  tcp://*)
    # If the CLI uses a hostname from this host namespace, resolve it to an IP that the Tambo
    # container can usually route to. Override with TAMBO_E2E_TAMBO_DOCKER_HOST when needed.
    if [[ -z "${TAMBO_E2E_TAMBO_DOCKER_HOST:-}" ]]; then
      endpoint_no_scheme="${TAMBO_DOCKER_ENDPOINT#tcp://}"
      endpoint_host="${endpoint_no_scheme%%:*}"
      endpoint_port="${endpoint_no_scheme#*:}"
      if [[ "$endpoint_host" != "$endpoint_port" ]] && command -v getent >/dev/null 2>&1; then
        resolved_ip="$(getent hosts "$endpoint_host" | awk '{print $1; exit}')"
        if [[ -n "$resolved_ip" ]]; then
          TAMBO_DOCKER_ENDPOINT="tcp://${resolved_ip}:${endpoint_port}"
        fi
      fi
    fi
    ;;
  *)
    fail "unsupported Docker endpoint for Tambo: $TAMBO_DOCKER_ENDPOINT"
    ;;
esac
if [[ "$TAMBO_DOCKER_ENDPOINT" == tcp://* ]]; then
  default_bind_addr="0.0.0.0"
  endpoint_no_scheme="${TAMBO_DOCKER_ENDPOINT#tcp://}"
  default_curl_host="${endpoint_no_scheme%%:*}"
else
  default_bind_addr="127.0.0.1"
  default_curl_host="127.0.0.1"
fi
HOST_BIND_ADDR="${TAMBO_E2E_HOST_BIND_ADDR:-$default_bind_addr}"
CURL_BASE_URL="${TAMBO_E2E_CURL_BASE_URL:-http://${default_curl_host}:${HOST_PORT}}"

log "Docker endpoint for Tambo container: $TAMBO_DOCKER_ENDPOINT"
log "Tambo published as ${HOST_BIND_ADDR}:${HOST_PORT}; curling ${CURL_BASE_URL}"

cat > "$TMPDIR/listener.py" <<'PY'
#!/usr/bin/env python3
import base64
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _handle(self):
        length = int(self.headers.get("Content-Length") or "0")
        body = self.rfile.read(length) if length else b""
        print(json.dumps({
            "method": self.command,
            "path": self.path,
            "content_type": self.headers.get("Content-Type", ""),
            "authorization": self.headers.get("Authorization", ""),
            "body": body.decode("utf-8", "replace"),
        }, sort_keys=True), flush=True)
        response = json.dumps({
            "ok": True,
            "method": self.command,
            "path": self.path,
            "headers": {k.lower(): v for k, v in self.headers.items()},
            "body": body.decode("utf-8", "replace"),
            "body_base64": base64.b64encode(body).decode("ascii"),
        }, sort_keys=True).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("X-Echo-Backend", "tambo-e2e-listener")
        self.send_header("Content-Length", str(len(response)))
        self.end_headers()
        self.wfile.write(response)

    def do_GET(self): self._handle()
    def do_POST(self): self._handle()
    def do_PUT(self): self._handle()
    def do_PATCH(self): self._handle()
    def do_DELETE(self): self._handle()

    def log_message(self, fmt, *args):
        print("http-log " + fmt % args, file=sys.stderr, flush=True)

ThreadingHTTPServer(("0.0.0.0", 8000), Handler).serve_forever()
PY

cat > "$TMPDIR/Dockerfile" <<'DOCKERFILE'
FROM python:3.13-alpine
COPY listener.py /listener.py
EXPOSE 8000
CMD ["python3", "/listener.py"]
DOCKERFILE

log "cleaning old e2e resources"
"$DOCKER_BIN" rm -f "$TAMBO_CONTAINER" "$BACKEND_CONTAINER" >/dev/null 2>&1 || true
"$DOCKER_BIN" network rm "$NETWORK" >/dev/null 2>&1 || true

log "building images"
"$DOCKER_BIN" build -t "$TAMBO_IMAGE" "$ROOT_DIR" >/dev/null
"$DOCKER_BIN" build -t "$BACKEND_IMAGE" "$TMPDIR" >/dev/null

log "creating network $NETWORK"
"$DOCKER_BIN" network create "$NETWORK" >/dev/null

log "starting labeled echo backend container"
"$DOCKER_BIN" run -d \
  --name "$BACKEND_CONTAINER" \
  --network "$NETWORK" \
  --label tambo.enabled=true \
  --label "tambo.model=$MODEL" \
  --label "tambo.aliases=$ALIAS" \
  --label tambo.port=8000 \
  "$BACKEND_IMAGE" >/dev/null

log "waiting for echo backend readiness"
for _ in $(seq 1 60); do
  if "$DOCKER_BIN" exec "$BACKEND_CONTAINER" python3 -c 'import urllib.request; urllib.request.urlopen("http://127.0.0.1:8000/ready", timeout=1).read()' >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done
"$DOCKER_BIN" exec "$BACKEND_CONTAINER" python3 -c 'import urllib.request; urllib.request.urlopen("http://127.0.0.1:8000/ready", timeout=1).read()' >/dev/null \
  || fail "echo backend did not become ready"

log "starting Tambo container on host port $HOST_PORT"
"$DOCKER_BIN" run -d \
  --name "$TAMBO_CONTAINER" \
  --network "$NETWORK" \
  -p "${HOST_BIND_ADDR}:${HOST_PORT}:8080" \
  -e TAMBO_LISTEN=:8080 \
  -e "TAMBO_BEARER_TOKEN=$TOKEN" \
  -e TAMBO_RESYNC_SECONDS=2 \
  -e TAMBO_RETRIES=0 \
  -e "TAMBO_DOCKER_SOCKET=$TAMBO_DOCKER_ENDPOINT" \
  "${DOCKER_RUN_DOCKER_ARGS[@]}" \
  "$TAMBO_IMAGE" >/dev/null

log "waiting for Tambo health"
for _ in $(seq 1 60); do
  if curl -fsS "${CURL_BASE_URL}/health" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done
curl -fsS "${CURL_BASE_URL}/health" >/dev/null || fail "Tambo did not become healthy"

log "waiting for Docker-label model discovery"
for _ in $(seq 1 60); do
  if curl -fsS -H "Authorization: Bearer $TOKEN" "${CURL_BASE_URL}/v1/models" | grep -q "\"id\":\"$MODEL\""; then
    break
  fi
  sleep 0.5
done
curl -fsS -H "Authorization: Bearer $TOKEN" "${CURL_BASE_URL}/v1/models" | grep -q "\"id\":\"$MODEL\"" \
  || fail "model $MODEL was not discovered by Tambo"
curl -fsS -H "Authorization: Bearer $TOKEN" "${CURL_BASE_URL}/v1/models" | grep -q "\"id\":\"$ALIAS\"" \
  || fail "alias $ALIAS was not discovered by Tambo"
curl -fsS -H "Authorization: Bearer $TOKEN" "${CURL_BASE_URL}/v1/models" | grep -q "\"id\":\"$PREFIXED_ALIAS\"" \
  || fail "prefixed alias $PREFIXED_ALIAS was not discovered by Tambo"

cat > "$REQUEST_FILE" <<JSON
{"model":"$PREFIXED_ALIAS","messages":[{"role":"user","content":"hello from tambo e2e"}],"temperature":0,"stream":false}
JSON

log "curling Tambo; expecting proxy to labeled backend"
status="$(curl -sS \
  -o "$RESPONSE_FILE" \
  -w '%{http_code}' \
  -X POST "${CURL_BASE_URL}/v1/chat/completions?trace=e2e" \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -H 'X-E2E-Header: tambo-proxy-test' \
  --data-binary "@$REQUEST_FILE")"

[[ "$status" == "200" ]] || fail "expected HTTP 200 from proxied request, got $status with body: $(cat "$RESPONSE_FILE")"

python3 - "$RESPONSE_FILE" "$REQUEST_FILE" "$MODEL" <<'PY'
import json
import sys
response_path, request_path, canonical_model = sys.argv[1:]
response = json.load(open(response_path))
sent = json.loads(open(request_path).read())
response_body = json.loads(response["body"])
assert response["ok"] is True, response
assert response["method"] == "POST", response
assert response["path"] == "/v1/chat/completions?trace=e2e", response
assert response_body == dict(sent, model=canonical_model), (response_body, sent)
headers = response["headers"]
assert headers.get("content-type") == "application/json", headers
assert headers.get("x-e2e-header") == "tambo-proxy-test", headers
print("alias request assertions passed: model rewritten to canonical")
PY

CANONICAL_REQUEST_FILE="$TMPDIR/request-canonical.json"
CANONICAL_RESPONSE_FILE="$TMPDIR/response-canonical.json"
cat > "$CANONICAL_REQUEST_FILE" <<JSON
{"model":"$MODEL","messages":[{"role":"user","content":"hello from tambo e2e"}],"temperature":0,"stream":false}
JSON

log "curling Tambo with canonical model; expecting byte-identical proxied body"
status="$(curl -sS \
  -o "$CANONICAL_RESPONSE_FILE" \
  -w '%{http_code}' \
  -X POST "${CURL_BASE_URL}/v1/chat/completions" \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary "@$CANONICAL_REQUEST_FILE")"

[[ "$status" == "200" ]] || fail "expected HTTP 200 from canonical proxied request, got $status with body: $(cat "$CANONICAL_RESPONSE_FILE")"

python3 - "$CANONICAL_RESPONSE_FILE" "$CANONICAL_REQUEST_FILE" <<'PY'
import json
import sys
response_path, request_path = sys.argv[1:]
response = json.load(open(response_path))
expected_body = open(request_path).read()
assert response["ok"] is True, response
assert response["body"] == expected_body, (response["body"], expected_body)
print("canonical request assertions passed: body byte-identical")
PY

if ! "$DOCKER_BIN" logs "$BACKEND_CONTAINER" 2>&1 | grep -q 'hello from tambo e2e'; then
  fail "backend logs did not show the proxied request body"
fi

log "PASS: curl -> Tambo -> labeled echo backend worked"
log "backend observed request:"
"$DOCKER_BIN" logs "$BACKEND_CONTAINER" 2>&1 | sed 's/^/[backend] /'

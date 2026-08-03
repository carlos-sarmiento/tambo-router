# Tambo

Tambo is a tiny Docker-label OpenAI-compatible API router. It sits behind
LiteLLM and forwards `/v1/*` requests to Docker containers that advertise a
model and optional aliases with labels.

LiteLLM keeps user-facing auth, budgets, rate limits, costs, logging, and
provider abstraction. Tambo only does:

- one shared bearer-token check
- Docker label discovery
- model-to-container routing
- faithful HTTP proxying

## Docker labels

A backend container is routable when it is running and has:

```yaml
labels:
  tambo.enabled: "true"
  tambo.port: "8000"
  tambo.model: "qwen3-32b"
  tambo.aliases: "qwen,openai/gpt-5"
```

`tambo.aliases` is optional. Its value is a comma-separated list; whitespace
and empty entries are ignored. Aliases may contain `/`. Each alias is advertised
by `/v1/models` in both its raw and `tambo/`-prefixed forms. For example,
`openai/gpt-5` routes as either `openai/gpt-5` or `tambo/openai/gpt-5`. Both
forms route to the same container as `tambo.model`.

Tambo preserves the requested model name in the proxied request body, so the
backend must accept the exact raw or prefixed alias used by the caller.

Aliases must be unique across all enabled containers. An alias that duplicates
another alias or canonical `tambo.model` registration is reported as a conflict
and is not routable.

Tambo builds upstream URLs as:

```text
http://<container-name>:<tambo.port>
```

The Tambo container must be attached to a Docker network where those container
names resolve. Tambo deliberately does not inspect container IPs or choose
Docker networks.

Mounting the Docker socket grants root-equivalent host access. The included
Dockerfile runs as root so it can read the common root-owned socket by default;
deploy with an explicit socket proxy or group mapping if you want tighter
isolation.

## Configuration

Environment variables:

```text
TAMBO_LISTEN=:8080
TAMBO_DOCKER_SOCKET=/var/run/docker.sock
TAMBO_BEARER_TOKEN=...
TAMBO_RETRIES=1
TAMBO_RETRY_BACKOFF_MS=150
TAMBO_UPSTREAM_TIMEOUT_SECONDS=600
TAMBO_RESYNC_SECONDS=30
TAMBO_REQUEST_LOGGING=false
TAMBO_REQUEST_LOG_BODIES=false
TAMBO_REQUEST_LOG_SENSITIVE_HEADERS=false
TAMBO_REQUEST_LOG_MAX_BODY_BYTES=16384
```

If `TAMBO_BEARER_TOKEN` is set, all `/v1/*` endpoints require
`Authorization: Bearer <token>`. `/health` endpoints are unauthenticated.

Set `TAMBO_REQUEST_LOGGING=true` to emit one structured log line for every HTTP
request, including requests that Tambo rejects before proxying. The log includes
method, path, query, status, duration, remote address, user agent, request
content length, and response bytes.

Set `TAMBO_REQUEST_LOG_BODIES=true` only while debugging to also log redacted
request/response headers and captured request/response bodies. Body capture is
capped by `TAMBO_REQUEST_LOG_MAX_BODY_BYTES`; larger bodies are truncated in the
log while the full request is still forwarded. Sensitive headers such as
`Authorization`, cookies, and API keys are logged as `[REDACTED]` by default.

If you need to debug exact authentication failures, set
`TAMBO_REQUEST_LOG_SENSITIVE_HEADERS=true` as well. This logs sensitive header
values, including `Authorization`, so only enable it briefly in trusted log
sinks and turn it back off after debugging.

## Endpoints

Router-owned endpoints:

- `GET /health`
- `GET /health/downstreams`
- `GET /v1/models`

All other `/v1/*` requests are forwarded when Tambo can extract a top-level
`model` from JSON or a `model` form field from multipart requests.

Tambo does not maintain an endpoint allowlist. If a backend does not support a
path, method, content type, or request shape, the backend response is passed
through unchanged.

## Run

```bash
go run ./cmd/tambo
```

Example container:

```yaml
services:
  tambo:
    image: tambo:latest
    environment:
      TAMBO_LISTEN: ":8080"
      TAMBO_BEARER_TOKEN: "change-me"
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
    networks: [models]

  vllm-qwen3-32b:
    image: vllm/vllm-openai:latest
    labels:
      tambo.enabled: "true"
      tambo.port: "8000"
      tambo.model: "qwen3-32b"
      tambo.aliases: "qwen,openai/gpt-5"
    networks: [models]

networks:
  models: {}
```

## Tests

Unit/in-process integration tests:

```bash
go test ./...
```

Docker e2e smoke test:

```bash
scripts/e2e-docker-proxy.sh
```

The e2e script builds the Tambo image, builds a tiny Python echo backend image,
runs both containers on a shared Docker network, labels the backend with
`tambo.enabled=true`, `tambo.model=<model>`, `tambo.aliases=<alias>`, and
`tambo.port=8000`, then sends a real `curl` request using `tambo/<alias>`
through Tambo and asserts the backend received the unchanged method, path,
query, headers, and body.

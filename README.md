# Tambo

Tambo is a tiny Docker-label OpenAI-compatible API router. It sits behind LiteLLM and forwards `/v1/*` requests to Docker containers that advertise exactly one model with labels.

LiteLLM keeps user-facing auth, budgets, rate limits, costs, logging, and provider abstraction. Tambo only does:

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
```

Tambo builds upstream URLs as:

```text
http://<container-name>:<tambo.port>
```

The Tambo container must be attached to a Docker network where those container names resolve. Tambo deliberately does not inspect container IPs or choose Docker networks.

Mounting the Docker socket grants root-equivalent host access. The included Dockerfile runs as root so it can read the common root-owned socket by default; deploy with an explicit socket proxy or group mapping if you want tighter isolation.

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
```

If `TAMBO_BEARER_TOKEN` is set, all `/v1/*` endpoints require `Authorization: Bearer <token>`. `/health` endpoints are unauthenticated.

## Endpoints

Router-owned endpoints:

- `GET /health`
- `GET /health/downstreams`
- `GET /v1/models`

All other `/v1/*` requests are forwarded when Tambo can extract a top-level `model` from JSON or a `model` form field from multipart requests.

Tambo does not maintain an endpoint allowlist. If a backend does not support a path, method, content type, or request shape, the backend response is passed through unchanged.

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

The e2e script builds the Tambo image, builds a tiny Python echo backend image, runs both containers on a shared Docker network, labels the backend with `tambo.enabled=true`, `tambo.model=<model>`, and `tambo.port=8000`, then sends a real `curl` request through Tambo and asserts the backend received the unchanged method, path, query, headers, and body.

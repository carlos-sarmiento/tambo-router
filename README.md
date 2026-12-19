# tambo-router

Tambo is a tiny Docker-label OpenAI-compatible API router. It sits behind a
gateway such as LiteLLM and forwards `/v1/*` requests to Docker containers that advertise a
model and optional aliases with labels.

LiteLLM keeps user-facing auth, budgets, rate limits, costs, logging, and
provider abstraction. Tambo only does:

- one shared bearer-token check
- Docker label discovery
- model-to-container routing
- alias-to-canonical model rewriting
- faithful HTTP proxying

This project is unrelated to [tambo-ai/tambo](https://github.com/tambo-ai/tambo).
The repository is named `tambo-router`; the binary, labels, and environment
variables keep the short name `tambo`.

## Quick start

Requirements: Docker. Build the image and start Tambo on a Docker network
shared with your model containers:

```bash
git clone https://github.com/carlos-sarmiento/tambo-router.git
cd tambo-router
docker build -t tambo-router .
docker network create models
export TAMBO_BEARER_TOKEN="$(openssl rand -hex 32)"
docker run -d --name tambo --network models \
  -p 127.0.0.1:8080:8080 \
  -e TAMBO_BEARER_TOKEN \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  tambo-router
curl http://127.0.0.1:8080/health
```

Images built from the default branch are also published as
`ghcr.io/carlos-sarmiento/tambo-router:latest` for linux/amd64 and
linux/arm64.

Then start any OpenAI-compatible server on the same network with the labels
below, and send requests to Tambo:

```bash
curl http://127.0.0.1:8080/v1/models -H "Authorization: Bearer $TAMBO_BEARER_TOKEN"
```

## Docker labels

A backend container is routable when it is running and has:

```yaml
labels:
  tambo.enabled: "true"
  tambo.port: "8000"
  tambo.model: "qwen3-32b"
  tambo.aliases: "qwen,openai/gpt-5"
  tambo.drop_headers: "X-Internal-Token,X-Trace-Metadata"
  tambo.drop_json_paths: "metadata.internal,messages[*].internal"
  tambo.map_json_values: "reasoning.effort:high=xhigh"
  tambo.set_json_values: "tools[?name=run_code].strict=true"
  tambo.input_modalities: "text,image"
  tambo.output_modalities: "text"
  tambo.tool_call: "true"
  tambo.reasoning_effort: "none,low,medium,xhigh"
```

`tambo.aliases` is optional. Its value is a comma-separated list; whitespace
and empty entries are ignored. Aliases may contain `/`. Each alias is advertised
by `/v1/models` in both its raw and `tambo/`-prefixed forms. For example,
`openai/gpt-5` routes as either `openai/gpt-5` or `tambo/openai/gpt-5`. Both
forms route to the same container as `tambo.model`.

For `GET /v1/models`, Tambo fetches each unique backend's native model list and
preserves every field on the canonical model object, including unknown and
nested extensions. Missing fields are filled recursively from the public
[models.dev](https://models.dev/) catalog; backend values always win. Every
alias is emitted as a separate model by copying that fully enriched canonical
object and changing only its `id`. Backend catalogs are cached in memory for 10
minutes and models.dev for 24 hours. Either source may fail without failing
discovery: Tambo uses its last-known-good value and ultimately falls back to the
minimal Docker-label model object.

The model-type labels are optional and describe the model for
`/v1/models` clients that must tell chat models from image, OCR,
transcription, upscaler, or embedding models:

- `tambo.input_modalities` and `tambo.output_modalities` are comma-separated
  lists drawn from `text`, `image`, `audio`, `video`, `pdf`, and `embedding`.
  Whitespace, case, duplicates, and empty entries are ignored.
- `tambo.tool_call` is `true` or `false`.
- `tambo.reasoning_effort` lists supported efforts, separated by commas:
  `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or `default`.
  Case, whitespace, duplicates, and empty entries are normalized. `off` is
  accepted as a label synonym for `none`, the advertised disabled value.
  For example, `none,low,medium,xhigh` publishes `reasoning: true` and
  `reasoning_options: [{"type":"effort","values":["none","low","medium","xhigh"]}]`.
  A list containing only `none` (or `off`) sets `reasoning: false` and removes
  upstream `reasoning_options`. An unset or blank label changes nothing.
  Only list values the backend actually supports. This metadata label does not
  rewrite requests or enable reasoning in the backend; use
  `tambo.map_json_values` separately if request spelling needs translation.

The backend's own model object is used first, then models.dev, and a defined
model-type label overrides both for its own field. These labels are meant for
models whose metadata is missing or wrong upstream, so a set label is treated as
a deliberate correction: `tambo.tool_call` replaces `tool_call`,
`tambo.input_modalities` replaces `modalities.input`, and
`tambo.output_modalities` replaces `modalities.output`. `tambo.reasoning_effort`
replaces `reasoning` and `reasoning_options`. When only one modality
label is set, the other side keeps its source value; a missing, `null`, or
non-object `modalities` is rebuilt from the labels. Unset labels change nothing,
so the source values, including `null`, pass through untouched. Every alias
carries the same values as the canonical model, and `/health/downstreams`
reports the parsed labels on each route as `input_modalities`,
`output_modalities`, `tool_call`, and `reasoning_effort`. An invalid model-type
label is ignored with a discovery warning; unlike the request labels below,
it does not make the container unroutable.

When a request uses a raw or prefixed alias, Tambo rewrites the model in the
forwarded body to the canonical `tambo.model` value, so backends only need to
serve their canonical model name. The rewrite covers top-level JSON `model`
fields and multipart `model` form fields; rewritten JSON bodies are re-encoded,
so field order may change while all other values are preserved. Requests that
already use the canonical model are forwarded byte-for-byte unchanged.

Every proxied response reports the model that served it in `X-Njia-Model`:
the canonical model Tambo forwarded to, after any alias rewrite. Only the
deepest hop that knows the model sets this header, so when a backend already
sends `X-Njia-Model`, Tambo passes the backend's value through unchanged.
Values that are not printable ASCII are omitted.

Aliases must be unique across all enabled containers. An alias that duplicates
another alias or canonical `tambo.model` registration is reported as a conflict
and is not routable.

The two `tambo.drop_*` labels are optional. Their values are comma-separated:

- `tambo.drop_headers` removes matching request headers before the request is
  sent to the model backend. Header names are case-insensitive.
- `tambo.drop_json_paths` removes matching values from JSON request bodies. It
  accepts dot properties, array indexes, wildcards, an optional `$` root, and
  bracket-quoted properties, such as `metadata.internal`, `items[0]`,
  `messages[*].internal`, or `$["property.with.dots"]`.

`tambo.map_json_values` is also optional and comma-separated. Each entry has
the form `path:from=to` and rewrites the string value at `path` to `to` only
when it exactly equals `from`, using the same path syntax as
`tambo.drop_json_paths`. It exists for backends that reject specific values of
otherwise-supported fields — for example, if a backend's Responses endpoint
accepts `reasoning.effort` values `none`, `low`, `medium`, and `xhigh` but
rejects `high`, `reasoning.effort:high=xhigh` keeps clients that hard-code `high`
working. Values are mapped before paths are dropped.

`tambo.set_json_values` is also optional and comma-separated. Each entry has
the form `path=value`, where `value` is a JSON literal: `true`, `false`,
`null`, a number, or a double-quoted string. The final path segment must name
a property; it is created or replaced on every object the rest of the path
reaches, and nothing happens where that parent is absent. For example,
`tools[?function.name=run_code].function.strict=true` turns on strict tool
calling for one Chat Completions tool, and `tools[?name=run_code].strict=true`
does the same for a Responses tool.

All three JSON labels accept the path syntax above plus array filters of the
form `[?path=value]`, which select the elements whose relative `path` holds
exactly the string `value` (quote the value if it contains `]`). Filter paths
name a single value, without wildcards or nested filters, and a label entry
cannot contain a comma. Tambo applies value mappings first, then drops, then
assignments, so a field can be dropped from every element and set again on the
filtered ones.

A configured header or JSON path that is absent from a request is a no-op, as
is a value mapping whose path is missing or holds a different value. Routes
without these labels are forwarded unchanged. JSON path filtering, value
mapping, and value assignment do not apply to multipart request bodies. When at
least one JSON path matches, the body is re-encoded after applying the change.

Invalid header names, unsupported JSON path syntax, or malformed value-map or
value-set entries make the container unroutable and surface a warning through discovery
logs and downstream health.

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
TAMBO_MAX_REQUEST_BODY_BYTES=104857600
TAMBO_PARALLEL=5
TAMBO_REQUEST_LOGGING=false
TAMBO_REQUEST_LOG_BODIES=false
TAMBO_REQUEST_LOG_SENSITIVE_HEADERS=false
TAMBO_REQUEST_LOG_MAX_BODY_BYTES=16384
TAMBO_TRUSTED_PROXIES=
```

If `TAMBO_BEARER_TOKEN` is set, all `/v1/*` endpoints require
`Authorization: Bearer <token>`, and so does `GET /health/downstreams`, which
lists container names, backend URLs, and label rules. `GET /health` stays
unauthenticated for liveness probes and reports only counts. The token is
compared in constant time, and a request with more than one `Authorization`
header is rejected.

The token belongs to Tambo: once Tambo has accepted it, the `Authorization`
header is removed before the request is proxied, so backends never receive
it. Backends that need their own credentials must get them some other way.
Without `TAMBO_BEARER_TOKEN`, Tambo checks nothing and forwards a client's
`Authorization` header unchanged.

When a backend cannot be reached, the client gets an OpenAI-style 502 (or
504 on timeout) naming only the model and a short reason. The container
name, backend URL, and underlying error are written to Tambo's log.

`TAMBO_TRUSTED_PROXIES` is a comma-separated list of IP addresses or CIDR
prefixes of reverse proxies in front of Tambo, for example the proxy
container's Docker network. A request from one of them keeps its
`X-Forwarded-For` chain, and Tambo appends the proxy's address. A request
from any other peer is treated as coming straight from the client: its
`Forwarded`, `X-Forwarded-*`, and `X-Real-Ip` headers are dropped and
`X-Forwarded-For` names only the peer. Unset means Tambo trusts no one.
An invalid entry stops Tambo at startup.

`TAMBO_MAX_REQUEST_BODY_BYTES` caps `/v1/*` request bodies, including
multipart uploads. Larger requests get an OpenAI-style 413
`request_too_large` error and never reach the backend. Responses are not
affected, so streams still flow chunk by chunk. Enforcing the cap in Tambo
means the reverse proxy in front of it needs no buffering middleware, which
would otherwise hold back streamed responses until they finish.

`TAMBO_PARALLEL` is the engine's parallel slot count (its `PARALLEL`
setting; set both from the same value). With it set, Tambo counts requests in
flight to the engine, from acceptance until the response finishes, errors, or
the client cancels, and adds
`X-Tambo-Slots: total=<parallel>; busy=<n>; free=<n>` to every response,
including errors, auth failures, and streams. `busy` may exceed `total` while
the engine queues; `free` never goes below 0. The reading is taken when the
response headers are sent, so a proxied request counts itself. The same
numbers are served as JSON (`{"total":5,"busy":2,"free":3}`) by
`GET /v1/slots`, which is authenticated like the rest of `/v1` and is not
counted. Njia reads the header to correct its pool member counts and strips
it before responses reach clients. Unset: no header and `/v1/slots` answers
404 `slots_unconfigured`.

The count covers every proxied `/v1` request this Tambo handles, whichever
container it routes to, so set `TAMBO_PARALLEL` only on a Tambo that fronts
one engine, such as a Tambo running next to a single inference server. On a Tambo routing to several
containers the reading would mix their traffic; leave it unset there.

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

The speech voice registry (`/v1/audio/voices` and `/v1/audio/voices/{name}`,
as served by sglang-omni and vLLM-Omni) has no model in its requests: list and
delete have no body, and an upload is a multipart clip without a `model`
field. Name the model in the query instead, for example
`GET /v1/audio/voices?model=fishaudio/drama-3`. Tambo routes these paths by
the `model` query parameter and never parses their body; it holds the raw
body (within `TAMBO_MAX_REQUEST_BODY_BYTES`, else 413 before the backend is
contacted) so a retry resends the same bytes. For an alias it rewrites only
the value of that parameter to the canonical `tambo.model`; the rest of the
query reaches the backend as sent.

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
    image: ghcr.io/carlos-sarmiento/tambo-router:latest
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
      tambo.drop_headers: "X-Internal-Token"
      tambo.drop_json_paths: "metadata.internal"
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
`tambo.port=8000`, then sends real `curl` requests through Tambo. The
`tambo/<alias>` request must reach the backend with the model rewritten to the
canonical `tambo.model` and every other field preserved; the canonical-model
request must reach the backend with a byte-identical body. Method, path, query,
and headers are asserted unchanged in both cases.

## Credits

Model metadata for `/v1/models` is filled in from [models.dev](https://models.dev/).

## License

Copyright (C) Carlos G. Sarmiento.

Licensed under the GNU Affero General Public License v3.0 or later
(`AGPL-3.0-or-later`). See [LICENSE](LICENSE).

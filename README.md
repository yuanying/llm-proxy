# llm-proxy

A pass-through proxy that serves one ChatGPT or xAI subscription to trusted callers on the Responses API. With xAI, callers can use tools such as `x_search` on a SuperGrok or X Premium subscription without holding its OAuth tokens.

Each proxy process holds and refreshes the token for one provider. The proxy replaces the caller's `Authorization` with the access token and forwards the request. ChatGPT is the default and keeps its existing request adjustment (see below). In xAI mode, the proxy forwards request bodies byte for byte. Response bodies are streamed through in both modes.

Choose one way to authenticate callers. Behind [gated](https://github.com/yuanying/gated), the proxy checks the signed `Gated-Assertion` header and the list of allowed subjects. Without gated, give each caller a separate Bearer token. The proxy checks the token against local files on every request.

Design decisions are in [`docs/adr/`](docs/adr/).

## What passes

| | |
|---|---|
| Routes | `POST /v1/responses` and `GET /v1/models` by default (exact paths). Other paths get 404, other methods 405 |
| Request headers changed | `Authorization` is replaced with the real token. `Cookie`, `Gated-*`, `Forwarded`, `X-Forwarded-*`, `X-Real-IP` and hop-by-hop headers are dropped. Everything else passes |
| `POST /v1/responses` body (OpenAI mode) | Read in full (up to 64 MiB; larger gets 413) and sent with the parts the subscription refuses taken out: the `configuration_update` input items and the top-level `prompt_cache_retention`, `prompt_cache_options`, `max_output_tokens` and `temperature`. When a `configuration_update` carried `reasoning.effort`, the last one's effort becomes the request's `reasoning.effort`. Everything else is kept, and a body with nothing to take out is sent byte for byte. A body that is not one JSON object, or that has a `Content-Encoding`, is sent as it is |
| Other request bodies, including all requests in xAI mode | Streamed through unread |
| Response | Passed back as it is, status, headers and body, compressed or not. Every write is flushed at once |
| Refusals | 401 without a valid assertion or caller token for the selected mode, 403 for a gated subject not allowed, 503 when there is no usable subscription token, 502 when the upstream does not answer |
| `GET /healthz` | 200, without an assertion or a token |

## Commands

`llm-proxy serve` runs the proxy. `llm-proxy login` signs in and writes the token file. For optional Prometheus metrics, run [`llm-proxy usage` and `llm-proxy usage-login`](#chatgpt-usage) separately. `llm-proxy version` prints the version.

Every flag can also be set with an environment variable: `LLM_PROXY_` followed by the flag name in upper case with `-` as `_` (for example `--data-dir` is `LLM_PROXY_DATA_DIR`). A flag on the command line wins.

### `serve`

| Flag | Default | |
|---|---|---|
| `--provider` | `openai` | `openai` for ChatGPT or `xai` for SuperGrok / X Premium |
| `--data-dir` | (required) | Directory holding `auth.json`. Use a separate directory for each provider. Only one `serve` may use a directory at a time |
| `--listen` | `:8080` | Address to listen on |
| `--upstream` | `https://api.openai.com/v1` or `https://api.x.ai/v1` | The URL that stands for `/v1`, selected by provider unless overridden |
| `--routes` | `POST /v1/responses,GET /v1/models` | Comma-separated `METHOD /v1/path` entries that pass |
| `--upstream-header-timeout` | `10m` | How long the upstream may take to send the response headers. The body has no limit |
| `--refresh-before` | `10m` | How long before expiry the access token is refreshed |
| `--caller-tokens-dir` | (required without gated) | Dedicated directory of caller tokens, one file per caller. The file name identifies the caller |
| `--gated-issuer` | (required with gated) | gated's central authentication host, as an `https://` origin |
| `--gated-jwks-url` | `<gated-issuer>/__gated/jwks.json` | Where gated publishes its keys |
| `--gated-audience` | (required with gated) | The proxy's public host name, as gated writes it in the assertion's `aud` |
| `--allowed-subjects` | (required with gated) | Comma-separated subjects let through, such as `system:serviceaccount:<namespace>:<name>` |
| `--insecure-skip-assertion` | `false` | Disable caller authentication. Anyone who reaches the proxy can then use the subscription |
| `--oauth-issuer` | `https://auth.openai.com` or `https://auth.x.ai` | Origin of the selected provider's OAuth token endpoint |

`serve` refuses to start if you combine `--caller-tokens-dir`, gated settings (`--gated-*` and `--allowed-subjects`), or `--insecure-skip-assertion`. It also refuses to start if you specify none of them.

For local authentication, use a dedicated directory. `serve` refuses to start if it cannot list `--caller-tokens-dir` or if its cleaned path matches `--data-dir`.

Put a different random token in each file, without the `Bearer` prefix. Encode random bytes as base64, base64url, or hex. Tokens must follow [RFC 6750's `b64token` syntax](https://www.rfc-editor.org/rfc/rfc6750#section-2.1). Use ASCII letters, digits, `-`, `.`, `_`, `~`, `+`, or `/`. Only trailing `=` padding is allowed. The proxy trims surrounding whitespace and skips directories and names starting with `.`. It accepts relative symlinks within the directory.

Send one `Authorization: Bearer <token>` header. If the proxy cannot read the directory or a caller file, or the token does not match exactly one caller, it returns 401. Check the proxy logs for the cause of a read failure. Replace or remove a file to rotate or revoke a token without restarting the proxy.

Without a token file for the selected provider, the proxy starts but answers 503 until a matching login writes one. The token is refreshed before requests and by a check every minute. A login written while the proxy runs is picked up without a restart.

Logs are JSON lines on standard error. Each request logs its method, path (without the query), status, duration and the subject from the assertion or the local caller's file name. A request the proxy took something out of logs one more line with its path, subject, and the names of what was changed: `dropped_fields`, `dropped_input_items` and `moved_fields`. Tokens, assertions, headers, bodies and the values of what was taken out are never logged.

### `login`

| Flag | Default | |
|---|---|---|
| `--provider` | `openai` | Use the same provider as `serve` |
| `--data-dir` | (required) | The same directory as `serve` |
| `--agent-name` | `llm-proxy` | OpenAI only: the name the login introduces itself with |
| `--callback-listen` | `127.0.0.1:1455` | OpenAI only: where to listen for the browser's callback. Empty to only take a pasted URL |
| `--timeout` | `10m` | How long to wait |
| `--oauth-issuer` | `https://auth.openai.com` or `https://auth.x.ai` | Origin of the selected provider's OAuth endpoints |
| `--xai-client-id` | pi's public xAI client ID | xAI only: OAuth public client ID used at login. Its value is saved with the grant for refresh |

#### Sign in with ChatGPT

The login prints a URL to open in a browser. After you approve, the browser is sent to `http://127.0.0.1:1455/auth/callback?...`. Hand that back in one of two ways:

- Paste it. The page does not open, but the address bar holds the whole URL. Copy it and paste it into the terminal running `llm-proxy login`.
- Forward the port. Start `kubectl port-forward <pod> 1455:1455` before logging in, and the browser delivers the callback by itself.

The login writes `auth.json` in the data directory and prints where. The installation's ID is kept in `device-id` beside it, so a later login is the same installation.

#### Sign in with SuperGrok or X Premium

Run `llm-proxy login --provider xai --data-dir <the xAI data directory>` where the token will be used. Open the URL it prints, enter the displayed user code, and approve the login. No callback or port-forward is needed. The command waits for approval and writes `auth.json`; the running xAI proxy picks it up without a restart.

The default routes include `GET /v1/models` because the xAI API exposes it. Subscription access is decided by xAI; the proxy returns any refusal unchanged. Callers can also specify a model ID directly in `POST /v1/responses`.

### ChatGPT usage

Run `llm-proxy usage` in a separate Pod to monitor the subscription's usage windows. It polls a private ChatGPT endpoint. It does not accept inference requests or change what `serve` forwards. The proxy's login does not grant access to this endpoint.

Do not share environment settings with `serve`. In particular, `LLM_PROXY_DATA_DIR` and `LLM_PROXY_LISTEN` also apply to the exporter.

| Flag | Default | Applies to | Purpose |
|---|---|---|---|
| `--data-dir` | Required | `usage`, `usage-login` | Dedicated directory for `usage-auth.json`. Do not mount the proxy's data volume here |
| `--listen` | `127.0.0.1:9090` | `usage` | HTTP address for `GET /metrics` and `GET /healthz` |
| `--interval` | `5m` | `usage` | Delay between polls, from `1m` to `24h` |

1. Use the same image as the proxy, with arguments `usage --data-dir /usage --listen :9090`. Use one replica, `Recreate`, and a separate persistent volume at `/usage` writable by uid 65532. Allow outbound HTTPS to `auth.openai.com` and `chatgpt.com`.
2. Restrict inbound traffic to Prometheus and health probes. The listener uses plain HTTP without authentication. Do not expose it publicly.
3. Run `kubectl exec -it <usage-pod> -- /llm-proxy usage-login --data-dir /usage`. Open `https://auth.openai.com/codex/device` in your browser, enter the code shown in the terminal and approve within 15 minutes. Use the account whose subscription you want to monitor. No callback or port forwarding is needed.
4. Scrape `GET /metrics`. The process polls at startup and picks up the new credential at the next poll. If access is revoked, run `usage-login` again. Protect the volume and restrict Pod exec access. The Codex credential also permits inference.

All metrics are gauges in Prometheus text format. The `window` label comes from the duration, not the order in the response. Only subscription-wide windows appear.

| Metric | Labels | Value |
|---|---|---|
| `llm_proxy_chatgpt_usage_ratio` | `window`, e.g. `5h` or `7d` | Fraction used, from 0 to 1 |
| `llm_proxy_chatgpt_reset_timestamp_seconds` | `window` | Unix time of the next reset, if known |
| `llm_proxy_chatgpt_fetch_success` | None | 1 if the latest poll succeeded, otherwise 0 |
| `llm_proxy_chatgpt_last_success_timestamp_seconds` | None | Unix time of the last successful poll, or 0 before the first success |

Scrapes never contact ChatGPT. A successful poll replaces all windows. Missing or null windows are not errors. If a window is present but unreadable, the exporter publishes the other readable windows, sets `fetch_success` to 0 and leaves the last success time unchanged.

If a poll fails without any usable data, the exporter keeps the previous reading. Each window disappears at its reset time or three polling intervals after it was read (15 minutes by default), whichever comes first. Missing data does not mean zero usage. `GET /healthz` stays healthy even before login or during an upstream outage. Monitor `llm_proxy_chatgpt_fetch_success` for collection errors.

A 401 triggers one token refresh and retry. If the refresh fails, the next poll can try again. If the new token also gets a 401, further 401s do not trigger another refresh until the exporter can read usage again. On 429, the exporter waits twice the polling interval or the `Retry-After` delay, whichever is longer, up to 24 hours.

## Running in Kubernetes

- One replica, with the `Recreate` strategy: two processes refreshing the same token cut each other off.
- The data directory on a persistent volume, writable by uid 65532 (the image runs as distroless's `nonroot`).
- With gated, use an Ingress served by gated. List the callers in both gated's `NetworkRoleBinding` and `--allowed-subjects`. Set `--gated-audience` to the Ingress host name.
- Without gated, use an internal Service and restrict access to caller Pods with a NetworkPolicy. Protect the path to the proxy from eavesdropping. The proxy listens over plain HTTP.
  - Mount the caller Secret read-only at `--caller-tokens-dir`, separate from `--data-dir`. Mount the whole directory, not a `subPath`, so [Secret updates reach the proxy](https://kubernetes.io/docs/concepts/configuration/secret/#using-secrets-as-files-from-a-pod). Give each caller only its own token.
- To log in: `kubectl exec -it <pod> -- /llm-proxy login --data-dir <the data directory>` (or set `LLM_PROXY_DATA_DIR` on the container and leave the flag out).
- To serve xAI alongside ChatGPT, use a separate deployment and persistent data directory. Set `--provider xai` on `serve` and add `--provider xai` to the login command in that Pod, or set `LLM_PROXY_PROVIDER=xai` for both.
- Probes on `GET /healthz`.

The image is `ghcr.io/yuanying/llm-proxy:<version>` for linux/amd64 and linux/arm64. Its default command is `serve`.

## Development

`make help` lists the targets. `make test` needs nothing but the Go toolchain; the upstream APIs, the OAuth endpoints and gated are fakes in the tests.

With Docker Buildx and GNU `readelf`, run `make image-check` to check that the binary in each image matches its target architecture. The Dockerfile leaves `TARGETOS` and `TARGETARCH` without defaults because defaults override the values BuildKit supplies for each platform.

## License

MIT

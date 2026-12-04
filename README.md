# ccode-si-bridge

Tiny Go reverse proxy that lets any OpenAI-compatible client — 9router, LiteLLM,
Open WebUI, a curl script — use a **CCode Pro** (`api.ccode.si`) API key,
including the free-plan models such as `deepseek-v4.1-flash-free`.

No dependencies. One binary. ~350 lines of Go, embedded dashboard included.

```
client  ──►  ccode-si-bridge :8902  ──►  https://api.ccode.si
             (User-Agent: Bun/…)
```

---

## Why this exists

`api.ccode.si` only serves free-plan models to requests that look like they come
from the CCode CLI. The check is the **User-Agent**: the CLI is a Bun binary and
sends `Bun/<version>`. Everything else is rejected:

```console
$ curl https://api.ccode.si/v1/chat/completions \
    -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
    -d '{"model":"deepseek-v4.1-flash-free","messages":[{"role":"user","content":"hi"}]}'
{"error":{"message":"Free usage works in the CCode app only. To use the API from other tools you need a paid plan: https://app.ccode.si/plans","type":"permission_error","code":"plan_required"}}

$ # same request, one more header:
$ curl … -H "User-Agent: Bun/1.4.2" …
{"id":"chatcmpl-req_…","model":"deepseek-v4.1-flash-free","choices":[…]}
```

Most clients let you set a base URL but not a User-Agent, so they can't talk to
this host directly. This proxy sets the header for you.

Second quirk: `GET /v1/models` upstream returns an **empty list**, so clients that
build their model picker from it show nothing. The proxy answers that endpoint
locally with the plan's model list.

---

## Quick start

Needs Go 1.22+ (built and tested with 1.27).

```bash
git clone https://github.com/ftuizi/ccode-si-bridge.git
cd ccode-si-bridge

go build -o ccode-proxy .        # produces ./ccode-proxy

LISTEN=:8902 ./ccode-proxy
```

Point your client at `http://127.0.0.1:8902/v1` and use your CCode key as the
API key. Model ids are unprefixed, exactly as upstream: `deepseek-v4.1-flash-free`,
`glm-5.3-free`, `kimi-k3.1-pro-free`, … (`GET /v1/models` lists all of them).

Smoke test:

```bash
curl http://127.0.0.1:8902/v1/chat/completions \
  -H "Authorization: Bearer $CCODE_KEY" -H "Content-Type: application/json" \
  -d '{"model":"deepseek-v4.1-flash-free","messages":[{"role":"user","content":"say hi"}]}'
```

### Install as a user service (Linux)

```bash
./install.sh                 # builds, installs ~/.config/systemd/user/ccode-si-bridge.service
DASH_PASS=s3cret ./install.sh  # same, but the dashboard asks admin / s3cret

systemctl --user status ccode-si-bridge
journalctl --user -u ccode-si-bridge -f
```

`install.sh` reads `LISTEN`, `UPSTREAM`, `DASH_PASS` and `BINDIR` (default
`~/.local/bin`) from the environment. Nothing runs as root.

---

## 9router setup

9router can't set a per-connection User-Agent, so it talks to the bridge instead
of the vendor host.

1. **Providers → Add → OpenAI Compatible**
2. Base URL: `http://host.docker.internal:8902/v1` when 9router runs in Docker,
   `http://127.0.0.1:8902/v1` when it runs on the host.
3. API key: your `sk-lg-…` CCode key.
4. Save, then pick a model (`ccode/deepseek-v4.1-flash-free` if you set the
   prefix to `ccode`).

For `host.docker.internal` on Linux, the container needs a host alias:

```yaml
services:
  9router:
    extra_hosts:
      - "host.docker.internal:host-gateway"
```

Appending the bridge to an **existing** provider node works too — just change its
base URL and keep the same key. Verify from inside the container:

```bash
docker exec 9router node -e "fetch('http://host.docker.internal:8902/v1/models').then(r=>r.json()).then(j=>console.log(j.data.length))"
```

---

## Dashboard

Open <http://127.0.0.1:8902/>:

- request count, errors, total tokens, uptime
- calls / errors / tokens per model, with a share bar
- the last 80 requests: time, model, status, latency, tokens, streaming or not

It is plain HTML + `fetch`, embedded in the binary — nothing to deploy, no build
step, no JS dependencies. Data lives in memory and resets when the process
restarts.

> **Exposure:** the bridge listens on `0.0.0.0` so containers can reach it. That
> also means the dashboard is readable by anything on the same network. Set
> `DASH_PASS` to require HTTP basic auth (`admin:<pass>`) on `/` and `/stats`.
> The `/v1/*` proxy routes themselves are never password-protected — your CCode
> key stays the credential there.

---

## Configuration

All settings are env vars; flags `-listen` / `-upstream` override them.

| Variable   | Default                   | Meaning                                              |
|------------|---------------------------|------------------------------------------------------|
| `LISTEN`   | `:8902`                    | Listen address (`0.0.0.0:8902`, `127.0.0.1:8902`, …) |
| `UPSTREAM` | `https://api.ccode.si`     | Upstream base URL, no trailing `/v1`                  |
| `DASH_PASS`| *(empty = open)*           | Password for the dashboard, user is `admin`           |

The rewritten User-Agent is `Bun/1.4.2` (what the current CCode CLI sends). If a
future CLI bumps its version and the host starts refusing again, update
`uaRewrite` in `main.go` and rebuild — or just set it with a one-line patch.

---

## Endpoints

| Path          | Behaviour                                                    |
|---------------|--------------------------------------------------------------|
| `/v1/models`  | answered locally: 14 model ids, upstream list is empty        |
| `/v1/*`       | proxied to `api.ccode.si`, User-Agent rewritten, SSE streamed |
| `/`           | dashboard                                                     |
| `/stats`      | dashboard data as JSON                                        |

Streaming (`"stream": true`) is passed through chunk by chunk. Token counts on
the dashboard come from the response's own `usage` block; streamed answers only
carry it when the caller asks (`stream_options.include_usage`), otherwise the
call is counted with 0 tokens.

---

## Development

```
main.go            proxy, stats, routes
dashboard.html     dashboard (embedded via go:embed)
main_test.go       self-check for the usage parser
```

```bash
go vet ./...
go test ./...
go build -o ccode-proxy .
```

The whole surface is stdlib: `net/http/httputil.ReverseProxy` for proxying,
`go:embed` for the dashboard, a mutex-guarded struct for stats.

---

## Troubleshooting

**`plan_required` — "Free usage works in the CCode app only."**
The request reached the host without the Bun User-Agent. Check the client really
uses this bridge as base URL (`http://…:8902/v1`) and not `api.ccode.si` directly.

**`model_not_found`**
Model ids have no provider prefix. Use `deepseek-v4.1-flash-free`, not
`ccode/deepseek-v4.1-flash-free` — the prefix belongs to the client config.

**Client shows no models**
It is fetching `/v1/models` from somewhere else, or from the upstream host
directly (that list is empty). Point it at the bridge.

**`502 upstream error` in the log, or `auth: Invalid API key`**
The key itself is wrong/revoked, or the client is bypassing the bridge. Test with
the curl above; a valid key plus the bridge returns 200.

**Port already in use**
Something else owns 8902: `ss -ltnp | grep 8902`, then run with `LISTEN=:8903`.

**`host.docker.internal` doesn't resolve**
Linux Docker needs the `extra_hosts: host-gateway` entry shown above; otherwise
use the docker bridge IP (`ip -4 addr show docker0` → usually `172.17.0.1`).

---

## Notes

- Your key never touches the bridge's disk; it is forwarded in the `Authorization`
  header exactly as the client sent it. Logs record method, path, model, status —
  no bodies, no credentials.
- Free-plan quota and pricing belong to CCode; this bridge only changes how the
  request looks on the wire for your own key. Check the provider's terms before
  pointing automation at it.
- `api.ccode.si` is a third-party service and can change its checks at any time.
  If it does, the fix normally lives in one function (`newProxy`).

## License

MIT — see [LICENSE](LICENSE).

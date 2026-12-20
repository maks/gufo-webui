# gufo-webui

Single-binary chat web UI for OpenAI-compatible inference servers (gufo,
crucible, llama-server, ...). It serves the llama.cpp chat UI and
reverse-proxies the API calls the UI makes (`/v1/*`, `/props`, `/health`) to
one or more upstream servers. UI and API share one origin, so there are no
CORS issues, and upstream API keys can be injected server-side so they never
appear in the browser.

With more than one upstream, `/v1/models` answers with the merged list of all
reachable servers, and every request routes to the upstream that serves the
model id in its body (`?model=` for `/props`). Unknown or missing model ids go
to the first upstream. `/health` reports healthy when any upstream answers.
Engines without a `/props` route answer 404 there; the UI logs a warning and
continues (it only uses props for display).

Because gufo is not byte-identical to llama-server, the proxy normalises a
few behaviours the UI relies on:

- `GET /props` gets `?model=<served>` injected (gufo requires it, llama-server does not), and an engine without a `/props` route gets a synthesized llama.cpp-style props built from its `/v1/models` entry (crucible), because the UI treats any `/props` failure as "server unavailable"
- `POST /v1/*` bodies without a `model` field get the served model filled in (llama-server defaults to its loaded model; the UI often omits it, e.g. for title generation)
- llama.cpp-UI-only request fields that an engine refuses (crucible rejects `backend_sampling`, `return_progress`, `reasoning_format`, `timings_per_token`) are learned per upstream: when an engine answers 400 with an `error.param`, the proxy strips that field for that engine and retries the request; later requests pre-strip it. gufo accepts every field, so its set stays empty and it loses nothing

## Build

Requires [Go](https://go.dev) 1.22+ (no third-party dependencies).

```bash
./build.sh          # or: go build -o gufo-webui .
```

The llama.cpp UI is the prerendered SvelteKit build checked in under `ui/`.

## Run

Start a gufo server first (any OpenAI-compatible endpoint will do), then:

```bash
./gufo-webui                                  # UI on http://127.0.0.1:3000 -> upstream http://127.0.0.1:8999
./gufo-webui -upstream http://127.0.0.1:9001  # point at another server
./gufo-webui -upstream http://127.0.0.1:8999,http://127.0.0.1:8790  # gufo + crucible, routed by model id
./gufo-webui -api-key s3cret                  # inject Bearer token on upstream requests
./gufo-webui -api-keys tok-a,tok-b            # one token per upstream, same order
./gufo-webui -listen 0.0.0.0:3000             # expose on the LAN
```

### Example launcher script

A small wrapper to keep in your path, with sane defaults and health checks:

```bash
#!/bin/bash
# run-gufo-webui.sh - launch the gufo web UI against a running gufo server.
set -euo pipefail

BIN="${GUFO_WEBUI_BIN:-$HOME/build/gufo-webui/gufo-webui}"
LISTEN="${LISTEN:-127.0.0.1:3000}"
UPSTREAM="${UPSTREAM:-http://127.0.0.1:8999}"
API_KEY="${API_KEY:-}"

if [ ! -x "$BIN" ]; then
  echo "gufo-webui binary not found at $BIN" >&2
  echo "build it with: $HOME/build/gufo-webui/build.sh" >&2
  exit 1
fi

if ! curl -sf -o /dev/null --max-time 3 "$UPSTREAM/health"; then
  echo "no gufo server answering at $UPSTREAM/health" >&2
  echo "start one first (or set UPSTREAM=...)" >&2
  exit 1
fi

echo "gufo server: $UPSTREAM (healthy)"
echo "web UI:      http://${LISTEN#*:}"

args=(-listen "$LISTEN" -upstream "$UPSTREAM")
[ -n "$API_KEY" ] && args+=(-api-key "$API_KEY")

exec "$BIN" "${args[@]}"
```

Run it with:

```bash
./run-gufo-webui.sh
# or override anything:
LISTEN=0.0.0.0:3000 UPSTREAM=http://gpu-box:8999 ./run-gufo-webui.sh
```

Then open http://localhost:3000 — chat history is kept by the UI in your
browser's localStorage.

## Install as a boot-time service (systemd)

A ready-made system unit ships as [gufo-webui.service](gufo-webui.service)
(edit `User=`, `-listen` and `-upstream` first if your setup differs).

**1. Install the binary to `/usr/local/bin`.** This matters: systemd is
denied by SELinux from executing binaries labelled `user_home_t` (anything
in your home directory), which shows up as
`status=203/EXEC ... Permission denied` in `systemctl status`.

```bash
./build.sh
sudo cp gufo-webui /usr/local/bin/gufo-webui
```

**2. Install and enable the unit:**

```bash
sudo cp gufo-webui.service /etc/systemd/system/gufo-webui.service
sudo systemctl daemon-reload
sudo systemctl enable --now gufo-webui
```

**3. Verify:**

```bash
systemctl status gufo-webui --no-pager   # expect: active (running)
ss -ltn | grep 3000                      # unit binds 0.0.0.0:3000 (LAN)
curl -s http://127.0.0.1:3000/health     # proxied upstream health JSON
journalctl -u gufo-webui -f              # logs
```

Notes:

- The binary does not need the gufo server up at start: it serves the UI
  immediately and answers `502` from API routes until the upstream appears,
  so boot order does not matter. (To autostart the gufo container itself at
  boot, look into podman Quadlet units.)
- **LAN access:** the shipped unit binds `0.0.0.0:3000` and the UI has no
  authentication — anyone on the network can use the model. Make sure your
  firewall allows the port (check with `sudo firewall-cmd --list-ports`)
  or change `-listen` to `127.0.0.1:3000` for local-only.
- If you had a manual `run-gufo-webui.sh` running, stop it first, or the
  service fails with `bind: address already in use`.
- A crash-looped service needs `sudo systemctl reset-failed gufo-webui`
  after fixing the cause.

**Updating after a code change:**

```bash
./build.sh && sudo cp gufo-webui /usr/local/bin/ && sudo systemctl restart gufo-webui
```

**Uninstall:**

```bash
sudo systemctl disable --now gufo-webui
sudo rm /etc/systemd/system/gufo-webui.service /usr/local/bin/gufo-webui
sudo systemctl daemon-reload
```

## Updating the UI from llama.cpp

```bash
rm -rf ui && cp -r ../llama.cpp/tools/ui/.svelte-kit/output/client ui \
  && cp ../llama.cpp/tools/ui/.svelte-kit/output/prerendered/pages/index.html ui/index.html
./build.sh
```

(If the llama.cpp checkout has no build output, run `npm ci && npm run build`
in `llama.cpp/tools/ui` first.)

## License

BSD 3-Clause — see [LICENSE](LICENSE). The embedded llama.cpp UI is covered
by its own MIT license (see the llama.cpp project).

# Gateway

- **One port for every engine.** `berth gateway` proxies OpenAI-style requests to the engine
  that serves the requested model, streaming.
- **Cold starts under a lease.** An engine with `start` and `serves` in `berth.toml` starts on
  the first request that names one of its models, through the `berth run` path: lease, drain
  of the holder, measured release, then the start. One start per engine, however many
  requests arrive while it loads.
- **Last switch wins.** Give gateway-started engines the priority of the engine they replace
  (`priority = "foreground"` next to a foreground llama-swap) and each side drains the other on
  demand. A lower priority waits behind the holder instead.
- **Clear failures.** Unknown model: 404. A start the broker refuses or an engine that exits
  before it answers: 503 with the reason, the engine's own failure line, a `Retry-After` and an
  error `code` a client can branch on: `outranked` (lost a juggle), `drained_while_starting`,
  `no_berth`, `not_ready`, `start_failed`, `engine_oom` (the engine could not get the GPU
  memory it asked for), `no_headroom` (a cold start would leave the machine short of RAM,
`--headroom-mib`) or `no_start`. An engine that crashes on start isn't started again on
  every retry: for 15 s, doubling to 5 min, the gateway answers at once with the same cause,
  and `Retry-After` says when the next start is allowed. A start that answers clears it. A
  model listed under `serves` by two engines fails `berth config check`.
- **Queue position.** A `not_ready` start whose lease is still in line for the card says where it
  stands. `X-Berth-Queue-Position` is its place in line, 1 for next. `X-Berth-Start-Estimate:
  45; lower-bound` is the seconds berthd expects the start to take once the card frees. It counts
  only the measured starts ahead in the queue and not the holder's time left, so treat it as a
  minimum. It is missing when nothing was measured. `Retry-After` is then the larger of that
  estimate and 30 s. A streaming request gets the same error as an SSE event, without these
  headers.
- **API key.** Bearer token or Anthropic-style `x-api-key` on every route; `berth key` prints it
  (created on first use, mode 600). Loopback only; browser origins and non-loopback Host names are
  refused.

The node key authenticates the client to the gateway and stays there. A proxied request carries the
engine's own key when its entry has one (`api_key_env` or `api_key_file`), and no `Authorization`
or `x-api-key` when it has none. A credential that will not resolve (an unset variable, an
unreadable file) sends no `Authorization` and logs one WARN line that names the engine and the
error, never the key.

## Switch engines by naming a model

Two engines that each want the whole card can't run together, and most harnesses can't start an engine
before they call it. `berth gateway` starts it for them. Give an engine a `start` command and the model names it
`serves` in `berth.toml`:

```toml
[[engine]]
name     = "strata"
type     = "strata"
url      = "http://127.0.0.1:8080"
start    = ["/path/to/strata/.venv/bin/python", "serve/server.py", "--engine", "strata",
            "--config", "strata-262k.json", "--port", "8080"]
serves   = ["router-strata", "qwen3.8-flash-next-iq2_xs"]
priority = "foreground"   # equal to the engine it replaces, so the last model you ask for wins
prefetch = ["/models/strata"]   # read into the page cache while the holder drains
# kv_snapshots    = "/home/you/.cache/berth/kv/strata"  # the --slot-save-path the saves and restores share
# kv_snapshots_mib = 16384
```

Run `berth gateway` (loopback `127.0.0.1:9799`; a user unit is in `contrib/berth-gateway.service`) and send
your requests there with the node's API key as the bearer token. The gateway creates the key on first start
(`~/.config/berth/api.key`, mode 600) and `berth key` prints it, so a client that runs commands for its key
never has the secret written into its config:

```json
{ "baseUrl": "http://127.0.0.1:9799/v1", "apiKey": "!berth key" }
```

Claude Code talks to the same port without translation: it sends the key in `x-api-key`, and the
gateway passes `/v1/messages`, `/v1/messages/count_tokens` and `/v1/responses` to the engine
with the same request format.

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:9799 ANTHROPIC_API_KEY=$(berth key) claude
```

To keep the client on one name when you change engines, add an alias to the
`[[engine]]` above:

```toml
aliases = { assistant = "router-strata" }
```

Run `berth config check` and restart the gateway. Both `assistant` and
`router-strata` appear in `GET /v1/models`. Send `"model":"assistant"` or
wait on `GET /v1/berth/wait?model=assistant`. The gateway sends the engine
its own model name and passes responses (including streams) through as is.
To switch, move the alias to the new engine and point it at a name in that
engine's `serves`. Aliases follow the same per-card uniqueness rule as
`serves` and cannot point to another alias.

When a llama-swap entry serves several models, `berth fit MODEL` checks the requested
child's lease on the router's card. If `fern` is running in the `west` group, `berth fit west`
still reports a running engine. A query for `orchard` needs a lease for `orchard` or for the
router itself to report a hot start. The switch book still measures starts by configured
engine. It has no timing for a child loaded internally by llama-swap.

If a client alias and an engine share a name, an exact engine name still wins for
`berth fit`. The gateway reads the model field as a model name or alias.

For each request the gateway:

1. reads the model name from the body;
2. hands the request straight to an engine that is up and lists that model (llama-swap and Ollama load
   their own models under their own leases);
3. otherwise starts the engine that `serves` it: as its own `berth run` process, under the same lease
   path (Berth drains the holder: llama-swap through its unload URL once its slots are idle, then
   SIGTERM, then SIGKILL), and the gateway waits until the new engine answers `/v1/models`;
4. proxies the request and streams tokens as the engine sends them.

On llama-swap, the gateway checks a prompt against the requested model's own
context window. If the model has not reported a window yet, the gateway lets
the request through. A different model on the same router can have a smaller
or larger window.

Requests that arrive during a start wait on that one start. A model no engine serves gets a 404, and a
start the broker refuses comes back as a 503 with the broker's reason. A start waits for the card no longer
than `--ready` (10 minutes); if the holder has not left by then, the request fails and the start is
dropped, so it cannot take the card hours later. Asking llama-swap for one of its
models later drains the gateway's engine the same way, so either side can take the card back.

**A slow engine can name a fallback.** An interactive client should not sit through a 90 s cold start
when an engine that needs no card can answer now. Give an engine a `fallback` (another engine in the
same file, such as a CPU llama-server) and a request that has waited `fallback_after` (10 s by
default) goes there instead, when the fallback answers its probe at that moment. The fallback is
never started, leased or drained by the gateway: one that is not answering means no fallback, and the
request keeps waiting for its own engine. The primary's start is never cancelled either way, so
requests that come later land on it. `fallback_model` names the model the fallback lists the request
under when the two disagree, a non-streaming answer carries `X-Berth-Fallback: <fallback>`, and a
streaming answer, whose headers went out with the keep-alive preamble, carries one
`: berth: fallback <fallback>` comment before its data. The fallback gets the request without the
node's `Authorization` header; when the fallback's entry has its own key (`api_key_env` or `api_key_file`),
that is the one the request carries. One hop, per engine, opt-in: `berth config check`
refuses chains and a fallback that is not an engine in the file.

```toml
[[engine]]
name     = "strata"
type     = "strata"
url      = "http://127.0.0.1:8080"
start    = ["/path/to/strata/.venv/bin/python", "serve/server.py", "--engine", "strata", "--port", "8080"]
serves   = ["qwen3.8-flash-next-iq2_xs"]
priority = "interactive"
fallback       = "strata-cpu"
fallback_after = "10s"
fallback_model = "qwen3.8-cpu"   # what the CPU server lists the model as

[[engine]]
name  = "strata-cpu"
type  = "llamacpp"
url   = "http://127.0.0.1:8010"
start = ["llama-server", "-m", "/models/qwen3.8-cpu.gguf", "--port", "8010"]   # no GPU
serves = ["qwen3.8-cpu"]
```

**A start reads the engine's files into the page cache while the holder drains.** Give an engine a
`prefetch` list of absolute files and directories, and the gateway asks the kernel to read them the
moment it decides to start that engine, before its `berth run` waits for the lease. The kernel reads
on its own schedule and takes the pages back when the machine needs the RAM, so a warm cache commits
no RAM of its own, and a start that finds its files still cached reads them from memory. A model
larger than the RAM the machine can spare gains little: its pages are pushed out as they are read. A directory means
its own files and not its subdirectories, and a file that cannot be asked for is one WARN line in the
gateway's journal while the start goes on. `berth prefetch MODEL` makes the same ask by hand.

**An agent context comes back without the prefill.** Give a llama-server engine `kv_snapshots`,
the same directory its `--slot-save-path` points at. On a drain, once every slot is idle, Berth asks
the engine to save each slot's prompt cache into that directory, records what each save wrote in a
ledger there, skips slots whose cache is empty, and trims the directory to `kv_snapshots_mib`
(16 GiB by default). When the gateway starts that engine again for the same model, it warms the
snapshots into the page cache during the wait, and the engine's empty slots restore their newest
snapshot once it answers, before the first request. A long agent conversation then switches and
switches back without prefilling again.

A warm cache is cached, never reserved: the pages sit in the kernel's page cache until the machine
needs the RAM, and a restore afterwards reads its bytes from the SSD again. Snapshots never cross
models: the restore takes only the files the ledger holds for the model the engine itself reports on
`/v1/models`. An engine that lists no model, or more than one (llama-swap lists every model it can
load), gets no snapshots, so a KV snapshot covers llama-swap's many-model entries only when
llama-swap gains per-model slots. An engine started without `--slot-save-path` says so, the drain
logs one line, and the switch is a plain one. The save step is bounded at 60 s and the restore at
30 s, so a failure on either side leaves the switch exactly as it was before.

A snapshot holds the slot's prompt tokens, so it is the conversation itself. Keep the directory
private to the user the engine runs as (`mkdir -p DIR && chmod 700 DIR`); Berth writes its ledger
there owner-only.

Measured on the reference RTX 4090 with the [swap bench](https://github.com/T-Crypt/berth/blob/main/contrib/bench/README.md) switching between
NInfer (through llama-swap) and Strata (262K context), both on an NVMe SSD, 2026-10-20 (two runs,
five switches each way):

| Switch | Drain of the holder | Request answered after |
|---|---|---|
| NInfer on an empty card | none | 12.2 s |
| Strata to NInfer | Strata released in 2.2 to 4.6 s | 15.4 to 17.5 s |
| NInfer to Strata, NInfer idle | NInfer released in 2.7 s | 74.8 s |
| NInfer to Strata, inside the juggle window | NInfer released in 1.5 to 3.1 s, after about 5 min | 71 to 85 s after the grant (Strata's own load) |

The bench asks for the other model the moment an answer ends, inside the 15 s juggle window, so
most switches to Strata also waited about 5 minutes behind the guard until llama-swap unloaded
NInfer on its own (374 to 388 s end to end). The one switch that came after NInfer sat idle
drained it at once.

At no point did the two engines hold the card at the same time.

**A gateway restart keeps its engines.** Each engine runs as its own `berth run` process, in a systemd
user scope on Linux (`systemd-run --user --scope`, when the user manager is reachable) so it is outside
the gateway service's cgroup, else in a new session. The gateway writes each started run, with its PID,
start time and lease, to a small file under the state directory (`~/.local/state/berth/gateway-engines.json`),
and the run's own output goes to `~/.local/state/berth/engines/<name>.log` (mode 600), never to a pipe the
gateway holds, so a gateway that stops cannot break an engine's writes. While the gateway runs it copies
the log to its own journal as well.
When the gateway comes back it reads that file and adopts every engine whose process is still the same
one, answering or still loading: the next request is proxied, not started again. Records for processes
that left are dropped. Restarting during a cold start (up to 85 s for Strata) costs nothing but the
restart itself.

**Stopping the gateway keeps its engines too.** Each engine runs outside the gateway's cgroup (above),
so stopping the gateway service does not stop the engines. They stay on the card under their own leases
and keep answering. `berth stop ENGINE` is how one is stopped on purpose, a parked or parking engine too. The daemon asks the engine's
leases to give the card back through the normal stop ladder, as when another engine asks for it, and a
lease frees only after a card read shows the engine's memory gone. `berth stop ENGINE --wait` follows
the daemon's event log until each requested lease has an outcome. It waits for every card of
a split model and reports each lease ID once. Exit 0 means all leases were freed. A runner that
refuses a drain stays active or parked. Its lease appears in `refused` (exit 1). A stuck share takes
precedence (exit 2, pointing at `berth reclaim` for the stuck leases).

**Long waits and idle clients.** Cold starts take 12-85 s (table above), and minutes when the juggle
guard holds a switch back: longer than many OpenAI clients wait before giving up. Streaming requests get the answer early: the gateway sends its SSE
headers (`Content-Type: text/event-stream`, `Cache-Control: no-cache`) right away and writes an SSE
comment every 10 s while the start runs, `: berth: loading strata, 34 s`, so proxies and clients keep
the connection and a reader sees the wait moving. Once the engine answers, its body streams on; a
start that fails sends one OpenAI-shaped error event with the same reason code the 503 path carries,
then `data: [DONE]`. Non-streaming requests are unchanged; if a client drops a long non-streamed
wait, raise its read timeout or make the request streamed. `GET /v1/berth/wait?model=NAME` blocks
until the engine answers (a failed start is the same 503), so a harness can pre-warm before its
first real request. The gateway serves `/v1/chat/completions`,
`/v1/completions`, `/v1/embeddings`, `/v1/messages`, `/v1/messages/count_tokens`, `/v1/responses`
and a merged `/v1/models`, plus the ComfyUI surface: `POST /prompt`
queues a workflow (starting ComfyUI under a lease when it is down, holding the request until its `/queue`
answers), while `/ws`, `/queue`, `/system_stats`, `/object_info`, `/history/`, `/view` and `/upload/`
proxy to a running ComfyUI. Every route
needs the key. The gateway listens
on loopback only, refuses a Host that is not a loopback name (DNS rebinding) and refuses any request that
carries a browser `Origin`, so a web page cannot start an engine. ComfyUI already hands off at a job boundary under a lease (`--drain-comfyui`); a drain first unloads its models via `POST /free`, and `--keep-comfyui-up` leaves the server on its port for OpenWebUI instead of stopping it.

### ComfyUI's own port behind Berth

`berth gateway --comfyui-listen 127.0.0.1:8189` serves a second port that looks like ComfyUI's own:
the web UI, its API, the websocket and any custom node's routes pass through unchanged, with no key,
and a browser may use it. A queued workflow (`POST /prompt`, or `POST /api/prompt` from the web UI)
first wakes a parked ComfyUI or starts a stopped one under its lease, as a person's switch, so it wins
the card from an engine of equal priority. Point clients, and anything that forwards ComfyUI to the
LAN, at this port instead of ComfyUI's, and none of them can send work to a ComfyUI that has no card.
The port serves only ComfyUI's routes: the gateway's `/v1/berth/switch` and the chat routes stay on
the keyed port. Like the gateway, it listens on loopback only.

With `on_busy = "queue"`, poll `GET /api/history/<berth id>` with the id returned by `POST /api/prompt`.
It returns `{}` while the workflow waits and the result under the same id once it runs.

## OpenAI and Anthropic SDKs

CI runs the official OpenAI and Anthropic Go SDKs against the gateway, with a fake engine behind it. The tests
cover chat completions, Responses and Anthropic messages, each plain and streamed, with tool calls and errors, on
an engine that is up and one the request starts. They are in
[`test/sdk`](https://github.com/T-Crypt/berth/tree/main/test/sdk). SDKs in other languages are not in CI.

Point the OpenAI SDK at `http://127.0.0.1:9799/v1` and the Anthropic SDK at `http://127.0.0.1:9799`, with the
node key as the API key. The OpenAI Go SDK v4 refuses to send a key over plain HTTP, so give it its loopback option:

```go
client := openai.NewClient(
	option.WithBaseURL("http://127.0.0.1:9799/v1"),
	option.WithAPIKey(key),
	option.WithUnsafeAllowHTTP(),
)
```

An error the gateway writes has the shape the route's SDK reads. On `/v1/messages` and `/v1/messages/count_tokens`
that is Anthropic's `{"type":"error","error":{...}}`, with Berth's own code in the message. Every other route gets
OpenAI's `{"error":{...}}` with the code in `code`.

## Find a request in the log

The gateway answers each request with one `X-Request-ID` header, on errors, refusals and streams too. It puts
the same value in `request_id` on each log line it writes for that request:

```sh
journalctl --user -u berth-gateway | grep request_id=op-42
```

- Send your own `X-Request-ID` and the gateway keeps it when it is one value of 1 to 64 letters, digits, `.`, `_`
  or `-`. It replaces any other value with a new random ID, so a client cannot forge a log line.
- The engine, the fallback or the peer gets the same ID in `X-Request-ID`. When it answers with an ID of its own,
  the gateway drops that one.
- The lines about an engine start carry the ID of the request that began the start. Requests that join it log
  under their own IDs.
- The gateway logs starts, refused starts, fallbacks and failures. A request that an engine answers leaves no line.
- Lines about the gateway's own files and its background work carry no `request_id`. The HTTP server refuses a
  request it cannot parse before the gateway sees it, so that answer has no ID.

## Timeouts and cancelled requests

| What happens | What the gateway does |
|---|---|
| The client leaves while the start is in line for the card | It ends the request. When no other request waits on that start, it takes the start out of the line, so the start does not drain the holder later. |
| The client leaves while the engine loads | It ends the request. The engine holds the card by then and keeps loading for the next request. |
| The client leaves while the engine answers | It closes its connection to the engine. An engine that watches its connection then stops generating. |
| The engine stalls, before its first byte or in the middle of a stream | It waits. The gateway sets no limit on an answer, because a long prefill and a stalled engine look the same from outside. Set a read timeout in your client. |
| The start estimate passes | Nothing changes. `X-Berth-Start-Estimate` is a lower bound for the client to read, and the gateway never acts on it. |
| `--ready` passes (10 minutes by default) | It answers 503 `not_ready`, or one error event on a stream. A start still in line leaves it, and an engine that is loading goes on. |
| The engine refuses or drops the connection before it answers | It answers 502 `engine_unreachable`. On a stream that already has its headers, it sends the same error as the last event. |
| The engine answers a streaming request with an error after the gateway sent the stream's headers | It sends the engine's error as the last event. An answer that is not an error object in the route's shape comes back quoted, with the code `engine_error`. |

Some starts stay in line after the last client leaves:

- A start for an engine that names a `fallback`. Later requests are meant to land on it.
- A start from `/v1/berth/switch`, `/v1/berth/batch` or the wake page. You asked for the engine, so it comes up
  after the call returns.
- A start that a gateway began before it was restarted.
- The wake of a parked engine. The request ends, and berthd still wakes the engine when its turn comes.

A client that times out and retries joins the line again at the end. If your client gives up sooner than a start
takes, stream the request, raise the client's timeout, or name an engine to `/v1/berth/switch` first.

A request for an engine that is draining waits until the drain ends, and `--ready` starts after that.

## What a switch costs

The gateway runs a start and sees both ends of it: the grant its run printed, which is
when the card showed free, and the engine's first answer. It times that pair for every
start it runs and keeps the last 20 times per engine and tier in a book
(`~/.local/state/berth/swapcost.json`), so it can price the next switch without guessing.
The wait for a free card belongs to the queue, not to the engine, so it is not part of the
figure. A failed start records nothing, and so does an engine the gateway does not start itself
(llama-swap's models load under llama-swap, so the gateway has nothing to time for them).

`GET /v1/berth/cost?engine=NAME` answers one estimate per tier, hot first. On the reference machine,
after five gateway starts of Strata from disk:

```bash
curl -s "http://127.0.0.1:9799/v1/berth/cost?engine=strata" -H "Authorization: Bearer $(berth key)"
```

```json
{"engine":"strata","estimates":[
  {"tier":"hot","took_ms":0,"samples":0,"known":true},
  {"tier":"warm","took_ms":0,"samples":0,"known":false},
  {"tier":"cool","took_ms":0,"samples":0,"known":false},
  {"tier":"cold","took_ms":72400,"samples":5,"known":true}]}
```

Hot, the engine already holding the card, is the free switch. Warm is a parked engine,
its weights in host RAM. Cool and cold split at half of the engine's files still held by
the kernel page cache. An estimate with `known:false` has no samples behind it, and its
`took_ms: 0` is not a prediction: a figure the gateway gives is one it measured.

`POST /v1/berth/plan` prices a chain an orchestrator declares ahead of time, one step per
switch, each naming the engine and the tier to find it in:

```bash
curl -s http://127.0.0.1:9799/v1/berth/plan -H "Authorization: Bearer $(berth key)" \
  -d '{"chain":[{"engine":"strata","tier":"cold"},{"engine":"comfyui","tier":"cold"},{"engine":"strata","tier":"cold"}]}'
```

```json
{"steps":[
  {"engine":"strata","tier":"cold","took_ms":72400,"samples":5,"known":true},
  {"engine":"comfyui","tier":"cold","took_ms":0,"samples":0,"known":false},
  {"engine":"strata","tier":"cold","took_ms":72400,"samples":5,"known":true}],
 "total_ms":144800,
 "unmeasured":1,
 "prefetch":["comfyui","strata",""],
 "keep_parked":["strata"]}
```

`total_ms` sums the known steps only: with `unmeasured` above 0 it is a lower bound, read
as "at least 145 s, 1 step unmeasured", never a promise. `prefetch` is per step, the engine
to warm while that step holds the card, and `keep_parked` lists the engines the chain comes
back to, which are worth parking in RAM instead of stopping and reloading. An unknown tier
or an engine `berth.toml` does not name is a 400 naming the step; a missing or wrong key
and any browser `Origin` are refused, as on every other route.

## Switch or stop an engine directly

A request naming a model switches the card on its own. To switch without sending a prompt, or to give the card back,
name the engine:

```sh
curl -s http://127.0.0.1:9799/v1/berth/switch -H "Authorization: Bearer $(berth key)" -d '{"engine":"strata"}'
curl -s http://127.0.0.1:9799/v1/berth/stop   -H "Authorization: Bearer $(berth key)" -d '{"engine":"strata"}'
curl -s http://127.0.0.1:9799/v1/berth/load   -H "Authorization: Bearer $(berth key)" -d '{"engine":"llama-swap","model":"qwen3.6-35b-a3b"}'
curl -s http://127.0.0.1:9799/v1/berth/batch  -H "Authorization: Bearer $(berth key)" -d '{"engine":"comfyui","grace":30}'
curl -s http://127.0.0.1:9799/v1/berth/yield  -H "Authorization: Bearer $(berth key)" -d '{"engine":"comfyui","seconds":120}'
```

- **Yield** is for a ComfyUI node that calls an LLM in the middle of a job (see [leasing](leasing.md), "A yield").
  `{"engine":"comfyui","seconds":120}` answers `200` once berthd has told ComfyUI's run, and the yield lasts the
  seconds given (absent: 300, at most 3600). `{"engine":"comfyui","end":true}` ends it and answers `200` only once
  ComfyUI holds the card again. An engine with no lease is a `409`, and so is one whose lease covers several cards,
  since that lease cannot park yet. An engine not in `berth.toml` is a `404`.

- **Batch** is `berth batch` on the network (see [leasing](leasing.md), "A batch"): `202` once berthd has the batch,
  and an engine with a `start` command is switched to as **Switch** does, so one call comes before the jobs.
  `"grace"` and `"max"` are seconds (absent: 30 and 14400). `{"engine":"comfyui","end":true}` ends it, and a `409`
  says there was none. An engine not in `berth.toml` is a `404`.

- **Switch** answers `202` once the start is under way, and starts the engine under a lease the same way a request
  would: the holder drains at its boundary first. It takes any engine with a `start` command; another is a `404`.
- **Stop** answers `202` with the leases berthd asked to give the card back, the same drain as `berth stop`. A
  pinned holder (a game, a render, `berth hold`) is a `409`: Berth never stops it from the network. An engine that is
  not running under a lease is a `409` too, and berthd not answering is a `503`.
- **Load** answers `202` once llama-swap is asked for the model, by a `GET` of `/upstream/MODEL/health` on it:
  llama-swap has no load call, and any request there starts the model. It takes an engine of `type = "llama-swap"`
  and a model that engine lists; another engine is a `409` and an unlisted model a `404`. A second load of the same
  model while one is under way joins it.

`GET /v1/berth/board` is the node in one read, for a board or a script: the card (who holds it, and whether it is
free, held, draining, in a VM or failing its probe), then every engine in `berth.toml` with its state (up, offline,
waiting, starting, failed), whether it can be switched to (`launch`) or stopped (`stoppable`), and its models with a
`loaded` flag from the engine's own reader (for llama-swap, its `/running` read with the board, so a load never reads cold
between llama-swap's answer and berthd's next read) and a `loading` flag while a load is under way or the engine reports the
model starting. Each engine also carries its `type`. `cards` lists every card the node governs, each with its name
on the node (`card`, such as `gpu1`), its base URL on this gateway (`base`, `/cards/gpu1/v1`), `cordoned` when
`berth cordon` closed it, and the holders on that card alone. Each engine names the cards its entry runs on
(`cards`), so a board for several cards can put each engine under its card.

## Book the card from an agent

An agent, a timer or another device books its own run on the card's schedule (read
[Book the card](leasing.md#book-the-card)) with the node's key:

```sh
K="Authorization: Bearer $(berth key)"
curl -s http://127.0.0.1:9799/v1/berth/schedule -H "$K"
curl -s http://127.0.0.1:9799/v1/berth/schedule -H "$K" \
  -d '{"who":"pi-pocket","engine":"pocket-train","start":"23:00","for":"5h","priority":"batch","days":7}'
curl -s -X PATCH  http://127.0.0.1:9799/v1/berth/schedule/b4 -H "$K" -d '{"start":"01:00"}'
curl -s -X DELETE http://127.0.0.1:9799/v1/berth/schedule/b4 -H "$K"
```

- `GET` is the scheduler in one read: `now`, `running` (the leases that hold a card), `queued` (the waiters in
  grant order) and `bookings` (every booking that has not ended, by start). A lease that a booking governs names it
  in `booking`.
- `POST` books a run and answers `201` with `bookings`, the bookings it made. `start` takes what
  `berth schedule --at` takes, and `for` is a length such as `5h` or `90m`. `days`, `earliest`, `card`, `priority`
  and `note` are optional. A clash or an invalid booking is a `409` with the reason, such as
  `run Sat 23:30-Sun 00:30 clashes with b1 (run for pi-pocket, Sat 23:00-Sun 04:00)`.
- `PATCH /v1/berth/schedule/ID` moves a run. It takes `start`, `for`, `priority` and `note`, keeps the rest and
  keeps the ID. `DELETE` cancels a run. Both answer `200` with the booking.

The gateway books, moves and cancels runs only. A priority change or downtime acts on everyone else's work, so it
is the operator's: `berth schedule`, or a paired device in the harbor. `PATCH` or `DELETE` on one is a `403`. Any
holder of the key can change any run; per-device ownership comes with device keys.

## One URL per card

On a node with several cards, each card has its own base URL on the gateway: `/cards/CARD/v1`, where `CARD` is
the card's name on the node (`gpu1`) or its PCI address. A request through it only reaches engines whose entry
runs on that card, and `GET /cards/CARD/v1/models` lists only their models. Chat, completions, embeddings and
`/v1/berth/wait` take the prefix.

One model can be served on several cards, one engine entry per card, each on its own port:

```toml
[[engine]]
name   = "qwen-gpu0"
type   = "llamacpp"
url    = "http://127.0.0.1:8080"
gpu    = "gpu0"
start  = ["llama-server", "-m", "/models/qwen.gguf", "--port", "8080"]
serves = ["qwen"]

[[engine]]
name   = "qwen-gpu1"
type   = "llamacpp"
url    = "http://127.0.0.1:8081"
gpu    = "gpu1"
start  = ["llama-server", "-m", "/models/qwen.gguf", "--port", "8081"]
serves = ["qwen"]
```

A client that works on gpu1 sets its base URL to `http://127.0.0.1:9799/cards/gpu1/v1` and keeps the model name.
`berth config check` still refuses two entries that serve one model on the same card, or where either names no
card.

A model known only from a live engine's list drops out of `GET /v1/models` and the card's list
while the engine is parked, draining, parking or releasing its lease, unless another eligible
engine lists it. Configured models and aliases stay listed so the gateway can start or resume them.

The gateway caches an engine's model list for 30 seconds. When the gateway sees the engine
go offline during model lookup or on the switchboard, it drops that list. The next lookup
after the engine comes back reads its new models, even at the same URL.

A request without the prefix picks the card itself. An engine that is up and lists the model answers first.
When several llama-swap routers list the model, the gateway prefers a router that already reports
the model ready. This can keep a different model loaded on the first card. It checks the model name
after applying each router's alias and still requires the name in that router's list. Equal choices
keep their order. A card-specific URL still limits the choice to that card.

A router can keep reporting a model ready while the last request finishes and the lease
drains. When the model's lease is leaving the card or parked in RAM, the gateway prefers a
ready copy on another router. If no such copy is available, the original listing is still
eligible.

For a model known only through live catalogs, `berth fit` uses the same router selection and
ranks the model's own lease on that router's card. A configured engine or model name still
takes precedence. The CLI reads the lists directly, so a change during the gateway's cache
interval can give the two commands different views.

Without a live listing, the gateway takes the card that costs least to reach, in this order:

1. the card where the model's engine is parked in RAM;
2. a free card: no lease, waiter, stowaway or active claim, and not in a VM;
3. a card whose holder drains the usual way;
4. a card a VM, a pinned lease (a game, a hold) or a cordon keeps, where the request waits.

Two cards of the same rank go to the entry that comes first in `berth.toml`.

- A card the node does not have answers `404` with the node's cards.
- A cordoned card ([Cordon a card](leasing.md#cordon-a-card)) still takes requests through its URL, and they wait
  in line.
- A model no engine on that card serves answers `404` naming the card.
- An engine berthd finds that has no entry in `berth.toml` belongs to no card here, so only the plain `/v1` URL
  reaches it.

## Models on another machine

A gateway can send a request for a model that no engine on its own node serves to another node on your
tailnet. That node's gateway runs the request, and its berthd leases its own card. A lease never crosses a
machine, so each node still decides alone what runs on its cards.

On the other node (`galaxy`), publish its gateway to the tailnet and let it answer to that name:

```bash
tailscale serve --bg --https=9799 http://127.0.0.1:9799
berth gateway --allow-host galaxy.tail2a8bb.ts.net
berth key                     # prints galaxy's node key
```

On this node, save galaxy's key in an owner-private file (`chmod 600`) and name the peer in `berth.toml`:

```toml
[[peer]]
name     = "galaxy"
url      = "https://galaxy.tail2a8bb.ts.net:9799"
key_file = "/home/you/.config/berth/peers/galaxy.key"
```

Restart the gateway. A plain `GET /v1/models` now also lists galaxy's models, with `owned_by` set to `galaxy`.
A chat, completion or embedding request for one of them goes to galaxy under galaxy's key. The client's key
is a credential for this node only and is not sent on.

- This node answers first. A request goes to a peer only when no engine here serves the model, and then to the
  first peer in `berth.toml` that lists it.
- `/cards/CARD/v1` URLs stay on this node.
- A peer's list is cached for 30 s. A peer that does not answer lists nothing, and this node's own models and
  `404`s are unchanged.
- A peer answers a list request with its own models only, never its peers' models. Two nodes that name each
  other therefore cannot send a request back and forth.
- The peer URL must be a `*.ts.net` name, a tailnet address (`100.64.0.0/10` or `fd7a:115c:a1e0::/48`) or
  loopback. `berth config check` refuses any other host, because the peer's key goes with every request.

## Run an engine whenever the card is free

Some work has no request to start it: a photo tagger on a schedule, an indexer, a transcription queue. Mark its
engine `background` and the gateway runs it whenever the card is free, at `batch` priority:

```toml
[[engine]]
name       = "pet-tagger"
type       = "custom"
url        = "http://127.0.0.1:8000"
health     = "/health"
start      = ["docker", "start", "-a", "immich-pet-tagger"]
container  = "immich-pet-tagger"   # the drain runs docker stop
needs_mib  = 2560
background = true
idle_after = "60s"                 # how long the card must stay free first (default 60 s)
window     = "23:00-07:00"         # optional: hold the engine to these hours
```

- **Free** means the card serves this machine (not in a VM, its probe answering), and no lease, waiter, stowaway or
  running claimed app is on it. A parked engine counts as holding it, so a background start never evicts what you
  parked in RAM.
- Once the card has been free for `idle_after`, the gateway starts the first background engine in `berth.toml`.
- `window = "23:00-07:00"` holds the engine to set hours, so the gateway never starts it outside them and a window
  close drains one that is already running at its boundary. Read:
  [Run work when you're away or power is cheap](leasing.md#run-work-when-youre-away-or-power-is-cheap).
- Any other request drains it, as it drains any `batch` lease. It stays out until the card has been free for
  `idle_after` again, so a game, a `berth hold` or an engine that stays loaded keeps it out for as long as they last.
- A desktop app with some card memory (a browser, a terminal) is a stowaway, so on a desktop the card is seldom
  free. List those apps in `berth.toml` and they no longer keep a background engine out. Their memory still counts as
  used when berthd decides what fits. `berth daemon --allow` takes the same list and replaces it when given.

  ```toml
  [squatters]
  allow = ["chrome", "WindowsTerminal", "notepad++"]   # parts of process names
  ```
- A card back from a VM is a free card, so a background engine also picks up after a VFIO session.
- On a machine with more than one card, the card is the one the entry's `gpu` names (the first card when it names
  none). A lease, a waiter or a stowaway on another card does not keep it out. A running claimed app does, because a
  claim holds every card unless its `gpu` names other cards.
- A background engine needs `start`, runs at `batch` and needs no `serves`. Starting the same entry with
  `berth run --as` also defaults to `batch`. An explicit `--priority` overrides it for that run.

An engine whose work needs a sidecar runs the same way as a Compose project. Set `compose` instead
of `container` and the lease covers every container of the project, so a second CUDA service is its
engine's memory rather than a stowaway:

```toml
[[engine]]
name       = "pet-tagger"
type       = "custom"
url        = "http://127.0.0.1:8000"
health     = "/health"
start      = ["docker", "compose", "-f", "/srv/tagger/compose.yaml", "up"]
compose    = "/srv/tagger/compose.yaml"   # absolute; set compose or container, not both
needs_mib  = 2560
background = true
```

A drain stops the project with `compose stop` and never `down`. On Windows the same two commands run,
and a container engine that is alone on the card is also charged the WSL VM's measured GPU usage when
that beats its `needs_mib`. Reading: [engines in a container or a Compose project](engines.md).

## Queue ComfyUI jobs while the card is away

With `on_busy = "queue"` on the ComfyUI engine, a workflow posted to `/prompt` while the card is out of reach (passed
through to a VM, or held by a game, a `berth hold` or a pinned app) does not wait on the connection. The gateway keeps
it on disk and answers at once, the way ComfyUI does, with a job id that starts with `berth-` and the reason in an
`X-Berth-Deferred` header:

```toml
[[engine]]
name     = "comfyui"
type     = "comfyui"
url      = "http://127.0.0.1:8188"
start    = ["comfy", "--workspace", "/path/to/comfy", "launch", "--", "--port", "8188"]
on_busy  = "queue"
```

When several ComfyUI engines are configured, the gateway checks the `on_busy` setting and card of the
engine selected for the prompt. A hold on another engine's card does not queue this workflow.

Once the card is free, the gateway starts ComfyUI and submits the queued jobs in the order they came.
Each engine has its own `--ready` timeout for a pass over the queue. If one times out, its remaining jobs
stay queued and the gateway continues with the other engines.
If another request has already started the same engine, the gateway can use that active lease when the card
is otherwise free and the engine does not park. The gateway checks the card before each submission. If the
card changes hands, the remaining workflows stay queued until it is free again. Poll
`GET /history/<berth id>`: it answers `{}` while the job waits and ComfyUI's entry, under the berth id, once it has
run. The queue survives a gateway restart (`comfyui-queue.json` in the state directory). Each workflow stays
with the engine name it was queued for, even if the configuration is reordered. If that entry is removed, the
workflow waits until a ComfyUI engine of that name has `on_busy = "queue"` again.

If the gateway cannot
read or save the queue, it answers `503` without a job id. Fix the file or its directory and retry the workflow.
If ComfyUI already accepted a job but the gateway cannot save its prompt id, the gateway pauses submissions
and retries the save on each queue check. Keep the gateway running while you restore storage. Restarting
before the gateway logs `comfyui queue saved after retry` can run that workflow again.

With the default, `on_busy = "wait"`, a `/prompt` waits under a lease like any other request.

## Open a stopped engine's web UI

A bookmark to ComfyUI or Strata's chat page is a dead link while that engine is stopped. Give the engine a
`gui` URL (where a browser reaches its web UI) next to its `start` command, and run the gateway with
`--gui-listen 127.0.0.1:9796`:

```toml
[[engine]]
name  = "comfyui"
type  = "comfyui"
url   = "http://127.0.0.1:8188"
start = ["comfy", "--workspace", "/path/to/comfy", "launch", "--", "--listen", "127.0.0.1", "--port", "8188"]
gui   = "https://box.tailnet.ts.net:8188/"
```

Point the bookmark (or a home-page tile) at `http://127.0.0.1:9796/gui/comfyui` instead:

- **ComfyUI answers:** the browser goes straight to its UI.
- **ComfyUI is stopped:** the page says so and lists what holds the card (`llama-swap (NInfer-27B)  active`), with a
  **Launch comfyui** button. Opening the page takes nothing; only Launch asks for the card.
- **After Launch:** the page says what the start waits for, in the broker's terms: "Waiting for strata release:
  finishing its current request", "Waiting for llama-swap (NInfer-27B) release: freeing its memory", then
  "loading comfyui". It opens the UI once ComfyUI answers. A failed start shows its reason code and a retry button.
- `/gui/` lists every engine in `berth.toml` with its live state. Any engine with a `start` command gets a Launch
  button there, with or without a `gui` URL, so a phone on the tailnet can switch the card to Strata or a
  llama-server too. An engine with no web UI shows **Running** once it answers.
- On a node with several cards, each row in `/gui/` also names its card. With one engine per card for a model
  ([One URL per card](#one-url-per-card)), the row you launch is the card you pick.

There is one switchboard: the harbor's SWITCH tab. `berth gateway --harbor URL` sends this index to it. `GET /gui/` and
`GET /` then answer 302 to `URL/#switch`, so an old bookmark of the engine list lands on the tab. Name the origin the
browser reaches the harbor at, the address `berth pair --url` takes (`https://box.tailnet.ts.net:9798` for a harbor
behind `tailscale serve`). A redirect only hands the browser that address, so a URL it cannot reach is a page that
never loads. `/gui/<engine>`, `/gui/<engine>/state`, `POST /gui/<engine>/wake` and `/gui/state` keep answering, so an
engine's own bookmark still opens its wake page, and the Host rule below covers those URLs too. Without `--harbor`,
`/gui/` is the index page and `/` redirects to it.

<p align="center"><img src="https://raw.githubusercontent.com/T-Crypt/berth/main/assets/preview-wake.png" alt="The gateway's wake page for comfyui: comfyui is offline and the card is free, with a Launch comfyui button" width="560"></p>

A start never runs two engines on the card at once. Berth drains the holder only at its boundary: llama-swap once its
slots are idle (`drain_post`), ComfyUI once its queue is empty (`drain_comfyui`), and a server with no unload URL
once its `/slots` show idle (`drain_slots`, below). A pinned holder (a game, a render, `berth hold`) is never stopped;
the page says so and the start waits until it ends.

The wake page needs no API key: it can only start an engine you gave a `start` command. It listens on
loopback and accepts only a loopback Host or a name in the gateway's `--allow-host` list, so a wake page you
open by name needs that name in `--allow-host` and its own forwarder to `--gui-listen` (one `tailscale serve`
target per port). Any other Host gets 403. It takes a start only as a POST from its own page, so another
site cannot make a visitor's browser drain the card.

## Run an engine under a resource-policy slice

`slice = "NAME.slice"` on an engine entry (or `berth run --slice NAME.slice`, which wins) places the engine's
transient scope under that slice: the slice unit's CPU, memory and swap limits cover the engine and every child
it forks, where the wrapper's own unit limits cover only the wrapper. The slice unit is your file: for example
a `[Slice]` drop with `MemorySwapMax = 0` keeps a model-resident engine from paging at all. Berth refuses a slice
name no unit can take before the engine starts; entries with no slice behave exactly as before, on every platform.

```toml
[[engine]]
name  = "llm"
type  = "llamacpp"
url   = "http://127.0.0.1:8080"
slice = "llm.slice"
```

## Drain a server at its request boundary

An engine with `/slots` but no unload URL (Strata, a bare llama-server) would otherwise get SIGTERM mid-request when
another engine asks for the card. `drain_slots` (or `berth run --drain-slots URL`) names its base URL: a drain waits
until no slot reports `is_processing`, then stops it.

```toml
[[engine]]
name        = "strata"
type        = "strata"
url         = "http://127.0.0.1:8080"
drain_slots = "http://127.0.0.1:8080"
```

The wait is unbounded by default, so a long generation is never cut off.
`drain_max` (or `berth run --drain-max DURATION`, which wins) sets a ceiling
on it: while the boundary is busy the wrapper prints a line each minute
naming the slots and how long they have been busy, and once the ceiling
passes it runs the normal stop ladder anyway and says so. With `--fail-closed`,
it refuses the drain and keeps the child and lease instead. The same ceiling
applies to a ComfyUI queue that will not empty.

A strictly higher-priority waiter also sets a ceiling of its own. When a
foreground request drains a batch job, the drain carries `[priority]
preempt_after` (default `"2m"`, `"0s"` or a negative value turns it off).
The shorter of `drain_max` and `preempt_after` ends the wait, so a batch job
that never reaches an idle boundary cannot keep the card. The line that ends
the wait names the waiter that needs it. Equal-priority drains, holds, pinned
leases and trainings get no ceiling.

Fail-closed also rejects missing or malformed slot states and unreadable queue states.
Without an explicit `drain_max`, slot checks and continuously unreadable ComfyUI queues
refuse after four times the run's grace interval. A readable busy ComfyUI queue still
waits without a deadline. A later drain can retry after the boundary recovers.
The default fail-open policy and native parking path remain unchanged.

## End a ComfyUI session

`exit_comfyui_idle = true` (or `--exit-comfyui-idle`) releases a run after
its first completed job. Existing history does not count as new work. Deleting the newest
record can reveal an older job. When its completion time is available, Berth checks that
it belongs to this session. Without timestamps, Berth uses the change of job ID.
`exit_comfyui_idle_after` (or `--exit-comfyui-idle-after`) also releases a
session that receives no work; zero leaves that wait without a deadline.
These options require `drain_comfyui` and cannot combine with `keep_comfyui_up`.

The session detector and daemon drains share one drain ticket. A refusal retains
the original session deadline and work evidence, then retries after recovery.
A readable busy queue is never treated as idle because history is unavailable.
Completed-session release ends the process; daemon-requested parking and resume
keep their native protocol and lease routing. Without these options, behavior
is unchanged.

## ComfyUI nodes that call other engines

Berth hands ComfyUI's card over once its queue is empty. Some nodes do their work outside the
queue. A chat panel or a prompt expander inside ComfyUI can call a model on llama-swap, and that
call can drain ComfyUI's own lease. Without `keep_comfyui_up`, the drain stops the ComfyUI server,
and the request that asked for the card dies with it.

Keep ComfyUI up on a drain and give it a short park ttl:

```toml
[[engine]]
name            = "comfyui"
type            = "comfyui"
url             = "http://127.0.0.1:8188"
drain_comfyui   = "http://127.0.0.1:8188"
keep_comfyui_up = true
park_ttl        = "10m"
```

A drain then unloads ComfyUI's models through `POST /free` and leaves the server running, so the
node's request finishes. The lease stays parked. After `park_ttl` Berth stops the server, which
frees the CUDA context it still holds (504 MiB on the reference card). That stop is a normal drain,
so a job ComfyUI is running at that moment finishes first. `park_ttl` works on any parked engine
and replaces `[park] ttl` (30 minutes by default) for that engine.

## Park in RAM (warm switch)

A drain today ends with the engine's weights on disk, and the next request
reloads them: tens of seconds every switch. Parking keeps the warm copy in
host RAM instead:

| Tier | Where the weights are | Switch back | RAM cost |
|---|---|---|---|
| hot | VRAM | now | none |
| warm (parked) | host RAM, held by the engine | seconds | its anon and shmem, committed while it lasts |
| cool | the kernel page cache | load minus disk | nothing committed |
| cold | disk | full cold start | none |

Config, one line per engine plus the node's budget:

```toml
[[engine]]
name       = "vllm-chat"
type       = "vllm"
url        = "http://127.0.0.1:8000"
park       = "hook"
park_url   = "http://127.0.0.1:8000/sleep?level=1"   # optional: each beats the built-in
resume_url = "http://127.0.0.1:8000/wake_up"
park_ttl   = "1h"                                     # optional: this engine's own ttl

[park]
floor_gib = 4.0        # RAM a park must leave the machine (default 4)
max_gib   = 48         # cap on all parked copies together (default: no cap)
ttl       = "30m"      # a parked copy is stopped after this long
residual_max_gib = 2   # card memory a parked engine may keep
pressure  = 10         # PSI "some avg10" that stops one parked copy (default 10)
```

- **How it runs.** A drain first waits for the engine's boundary (idle
  slots, or an empty ComfyUI queue), then asks berthd to admit the park:
  admission measures the machine's available RAM, and a park that would
  leave less than the floor is refused quietly, so the drain runs as
  today. On admission the wrapper calls the engine's own offload hook and
  records the park; the lease stays parked, the card's residual counts, and
  a waiter builds beside it. The next request sends the resume, and the
  engine serves again in seconds.
- **What a parked engine holds.** Berth reads the RAM a parked engine holds
  from its berth scope's cgroup: anon plus shmem in `memory.stat`, and not
  the page cache, which the kernel already counts as available. Where the
  run has no berth scope (Windows, a container), Berth counts the engine's
  VRAM footprint instead. Admission charges a park what the engine's last
  park added, the RAM it grew by while parking, because the RAM it held
  while it served was already out of the kernel's available figure.
- **RAM the card's holder will take back.** A ComfyUI video render can hold
  40 GiB of RAM, drop to a few GiB between stages, and climb again. Berth
  reads each running engine's scope every tick and keeps its peak, and
  remembers the most RAM any run of that engine held. Admission subtracts
  what the holder, and every engine waiting for the card, is expected to
  climb back to: its peak less what it holds now. A park that would only
  fit while the render is between stages is refused, and the refusal names
  the engine it kept the RAM for. An engine Berth has never measured books
  nothing, so the first long render after an update is not covered.
- **First for the OOM killer.** On Linux, a parked engine's processes get `oom_score_adj` 1000 while they are
  parked. If RAM still runs out, the kernel or earlyoom kills the parked copy, which only saves a reload, and not
  the job on the card. A resume, or a client that wakes the engine directly, gives each process its own score back.
  An evicted engine keeps 1000 while it stops.
- **Adapters.** ComfyUI needs nothing: its unload keeps the models in RAM
  until memory pressure. vLLM needs `--enable-sleep-mode` and
  `VLLM_SERVER_DEV_MODE=1` in the start command. SGLang needs
  `--enable-memory-saver --enable-weights-cpu-backup`. Any other engine can
  speak the park protocol (`contrib/PARK-PROTOCOL.md`): Berth probes
  `GET /berth/state` once and uses it when the endpoint answers.
- **Custom hooks.** A `park_url` or `resume_url` gets a `POST` with the body
  `{}` and `Content-Type: application/json`, plus the engine's key when the
  entry sets `api_key_env` or `api_key_file`. An answer outside 2xx fails
  the park, and the engine drains the usual way. Strata's own unload and
  load calls fit this shape:

  ```toml
  [[engine]]
  name        = "strata"
  type        = "strata"
  url         = "http://127.0.0.1:8080"
  park        = "hook"
  park_url    = "http://127.0.0.1:8080/v1/unload"
  resume_url  = "http://127.0.0.1:8080/v1/load"
  api_key_env = "STRATA_API_KEY"   # only when the server has a key
  ```

  An unload drops the model and keeps the server up, so the park costs
  about no RAM, and a resume reloads the model from disk at the cost of a
  normal load. Strata refuses an unload while a request runs (409), so
  that park fails and the engine drains.
- **Stopping a running engine.** `berth stop ENGINE` asks the wrapper to exit
  after its job boundary, even if a waiter already asked it to drain. The
  wrapper skips parking for this stop. If it refuses the drain and keeps
  serving, a later scheduler drain can park the engine again.
- **Eviction.** A parked copy is stopped, least recently parked first,
  when it passes its ttl, when the machine's available RAM falls under the
  floor, or one step at a time under memory pressure. Stopping a parked
  engine is a drain, and its run is Berth's own, so the stop is graceful.
  `floor_gib = 0` turns the RAM check off, and a `pressure` of 100 or more
  turns the pressure check off, since the figure never passes 100.
  `berth config check` warns about each.
  The engine's log says why first: `stopping parked comfyui instead of
  parking it again: evicted: ...`.
- **Woken directly.** A parked engine still answers on its own port. A
  client that sends it work there (a ComfyUI `/prompt` on :8188) loads the
  weights back onto the card with no resume. Once the card shows more than
  `residual_max_gib` for that engine, berthd treats it as awake:
  `lease.unparked` names what it loaded, the lease is active again, and the
  next drain parks it again. A load while another engine holds the card can
  still fail for lack of memory, so send work through the gateway, which
  resumes the lease first.
- **Waking by hand.** `berth resume ENGINE` puts a parked engine back on the
  card. Restarting its unit (`systemctl --user start comfyui-berth`) does
  nothing while the park holds the lease, because the `berth run` wrapper is
  still running.
- **Engines with no offload call.** llama.cpp, NInfer and other llama-swap
  models park through NVIDIA's `cuda-checkpoint` (driver 550 or later, on
  `PATH`), which moves the engine's device memory into its own RAM and back
  with no change to the engine. A checkpointed engine blocks inside CUDA, so
  it may only sleep behind a front: `berth run --front` takes the port
  llama-swap assigns, starts the engine on a free port at `{{BERTH_PORT}}`,
  holds requests while the engine sleeps, and asks for the card back on the
  first one. Before the checkpoint the front waits for the requests in
  flight. In a llama-swap entry:

  ```yaml
  cmd: >
    berth run --as NInfer-27B --group llama-swap --priority foreground
    --park checkpoint --front 127.0.0.1:${PORT} --
    ninfer-serve --host 127.0.0.1 --port {{BERTH_PORT}} ...
  ```

  An engine the gateway starts gets the same door from its entry:

  ```toml
  [[engine]]
  name    = "NInfer-27B"
  type    = "llamacpp"
  url     = "http://127.0.0.1:20000"   # read as the front
  serves  = ["NInfer-27B"]
  park    = "checkpoint"
  front   = "127.0.0.1:20000"
  start   = ["ninfer-serve", "--host", "127.0.0.1", "--port", "{{BERTH_PORT}}"]
  ```

  `front` must be a loopback host:port, it needs `park = "checkpoint"`, and
  `start` must carry `{{BERTH_PORT}}` where the engine's port goes. The
  gateway proxies to the front and resumes a parked lease before it
  forwards. Its engine reader and probes also read the front, so a `url`
  that differs is replaced by `http://front`. `berth run --front` still wins
  over the entry. `front` is refused on a `type = "comfyui"` entry: its
  `/ws` stays open for the browser session, so a drain never closes the
  door, and its `/system_stats` and `/object_info` reads do not wake a
  parked engine.

  On an RTX 4090 the restore of a 23.1 GB NInfer takes 3.3 s, where a reload
  takes 14 s; for a llama-server that loads from the page cache in 5 s the
  gain is small. llama-swap still stops an idle model after its `ttl`, so set
  the ttl longer than the time you spend in the other engine. A missing
  `cuda-checkpoint` leaves the drain as it was, with a warning. A checkpointed
  engine cannot act on SIGTERM, because its CUDA calls block. A stop signal,
  `berth stop` or an eviction therefore kills it at once, so a parked engine
  never stays alive holding its weights in RAM after llama-swap unloads it.

### Unpark now, or switch parking off

Parking is automatic, but you decide when RAM matters more than a warm switch:

```bash
berth unpark ninfer      # drop one parked engine from RAM now (by name or family)
berth unpark --all       # drop every parked engine
berth park off           # stop parking: evicts what is parked, every later drain stops its engine
berth park on            # parking back on
berth park               # the switch, as now (--format json for scripts)
```

`berth unpark` only touches parked engines: one that is running on the card is
`berth stop`'s. Each evicted engine stops through its own wrapper, as a ttl
eviction stops it, and the next request starts it cold. Nothing parked is no
error, so a long job that needs the machine's RAM (a two-hour ComfyUI video,
say) can run `berth unpark --all` before it starts. The switch lives in the
daemon: a restart of berthd starts with parking on. `berth status --format json`
carries `park_off` while it is off.

## Engines that need the whole machine

Some engines use more than the card. Strata fills the card and pins 40 GiB of RAM for its experts, and it
reads the rest from the disk. A parked engine beside it takes from both. A parked ComfyUI keeps a CUDA
context of about 530 MiB on the card, so Strata's expert cache comes out that much smaller. A parked NInfer
keeps 22 GiB or more in RAM, which leaves Strata's 40 GiB to swap.

Mark such an engine `whole_machine`:

```toml
[[engine]]
name          = "strata"
type          = "strata"
url           = "http://127.0.0.1:8080"
whole_machine = true
```

- **What it changes.** While the engine waits for its card, berthd refuses every park on that card. The
  engine it drains is stopped instead, and a parked engine is evicted before the grant, whatever its
  residual. When the engine starts, nothing else holds the card or a RAM copy.
- **What it leaves alone.** Engines that switch among themselves (llama-swap, Ollama, ComfyUI) still park
  beside each other. Only a switch to the whole-machine engine stops them.

## Lending part of a card

A sized engine that does not fit beside a serving holder waits for that holder to
drain. A lend asks the holder to give the shortfall to the waiter and keep
serving: its engine shrinks a cache it can shrink, the card shows the memory
free, and the waiter builds beside it. When the borrower is gone, the holder is
asked to grow back. The holder answers requests the whole time, and nothing is
reloaded.

- **Who can lend.** Only a run whose entry sets `lend = "hook"`, and its wrapper
  says so when it takes the lease, so berthd never asks a run that cannot answer.
  An engine that serves the routes in
  [contrib/LEND-PROTOCOL.md](https://github.com/T-Crypt/berth/blob/main/contrib/LEND-PROTOCOL.md) is reached at its
  `lend_url`. Strata's `/v1/vram` is built in, so a `type = "strata"` entry needs
  `lend = "hook"` alone and a server started with `--vram-elastic`.

  ```toml
  [[engine]]
  name     = "maya"
  type     = "custom"
  url      = "http://127.0.0.1:9000"
  lend     = "hook"
  lend_url = "http://127.0.0.1:9000"
  ```

  `berth config check` warns about a `lend_url` on an entry that does not set
  `lend = "hook"`, and about `lend = "hook"` on a kind with no built-in calls and
  no `lend_url`. An APU lease is exclusive and a sized wait there is refused, so
  nothing is ever asked on an APU.

- **When it is asked.** Where a sized waiter does not fit, the holder asked for the
  whole card, and the cheaper options have already failed: fitting now, or fitting
  beside a parked residual. The ask goes to the first holder a drain would have
  been allowed to take, and that holder's budget must be at least the shortfall. A
  holder that is pinned, holds the card, is inside its `min_turn`, or is kept by a
  juggle is never asked: priorities and holds still decide whether a holder gives
  room at all, the lend only decides how. One lend is open per holder at a time,
  and a lease in a lend is never parked at the same time.

- **What is counted, and when.** The ask names the shortfall in MiB, the card's
  last free figure and the card's PCI address. The holder keeps counting the whole
  card until a card read taken after the engine answered shows the borrower's need
  plus the card's reserve free. That read is what stops the lent memory from
  counting against the holder, and only after it is the borrower granted: an
  engine's word never frees memory. The holder stays `active` in `berth status`
  throughout, and its HOLDS is what the driver measures under it.

- **Taking it back.** The holder is asked for its memory once the borrower's lease
  is released and the card shows that memory gone, and only when the card has room
  for it again: a lease granted into that space holds the take-back until it lets
  go. A refusal that says the memory is still in use leaves it lent, and the ask
  goes out again on a later tick, no more than once a second.

- **The way back.** A lend is not a sleep. The holder stays active and drainable,
  and a lend the engine refuses, or one the card has not confirmed within
  `--release-grace` (30 s), falls through to the park or drain that would have run
  anyway. A drain or a release of the holder drops the lend. The engine is
  stopping, and the borrower may still hold that memory, so Berth does not ask
  for it back. A borrower that gives up waiting hands the memory back, so the
  next waiter may have it. A lend the engine did not answer in time (its `503`)
  counts as refused for that waiter. The engine may still give that memory, and
  the wrapper watches for it: it reads the engine's ledger at `GET /vram/state`
  for 30 s and takes back, at once, any lend that lands. The wrapper
  also keeps the ledger of its run's open lends, so a `berthd` restart does not
  lose them: its re-attach names the ticket and its bytes, the new daemon counts
  the holder's budget less that lend, and the take-back goes out once the card
  has room.

- **On the record.** `lease.lending`, `lease.lent`, `lease.returned` and
  `lease.lend_failed` name the engines and the MiB on `berth events --format json`
  and in the harbor's stream. What a holder has lent is not a column of
  `berth status` in this release.

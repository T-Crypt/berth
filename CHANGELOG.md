# Changelog

Every notable change to Berth is recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); each tagged version
has a matching GitHub release whose body comes from its section below.

## [Unreleased]

### Changed

- The gateway is out of preview. CI runs the official OpenAI and Anthropic Go SDKs against it:
  chat completions, Responses and Anthropic messages, with streaming, tool calls and errors. (#382)

### Fixed

- Berth counts all of a ComfyUI server's workers before asking it to unload, up to the memory the card reports in use.
- Removing a ComfyUI history entry no longer ends an idle session when the next visible job finished before the run started.
- The gateway no longer refuses a prompt for one llama-swap model based on another model's context window.
- An engine with `whole_machine = true` now takes the card to itself even when it also sets `needs_mib`.
- `berth run` now keeps a background engine at batch priority when neither the file nor `--priority` sets it.
- A queue bump, priority change or manual switch now follows a multi-card request onto every
  card, even while it is joining the queues. A request moved to the front can start immediately.
- A streamed request that started its engine now gets an error event when the engine then refuses
  it or drops the connection. Before, the stream ended with no error, which an SDK reads as an
  empty answer. (#382)
- `berth stop --wait` reports a refused drain and exits 1 when the model keeps its lease.
- `berth stop --wait` now waits for every card of a split model and reports the lease stuck if any share is stuck.
- `berth stop` now stops a running engine that supports parking instead of leaving it in RAM.
- The RAM cap includes parks in progress and engines waiting for a wake grant. Berth keeps
  evicting old copies if expired ones leave too little free RAM. A parked engine no longer
  lets a whole-card start skip the free memory check.
- A parked engine keeps its RAM accounting during a stop and can still be resumed if the
  runner refuses the drain.
- An engine that drops the connection before it answers gives a 502 with the code
  `engine_unreachable` and the reason. Before, the body was empty. (#382)
- ComfyUI workflows stay with their selected engine and keep a unique, retrievable job id
  across retries. The gateway returns 503 on a failed enqueue and retries saving accepted prompt
  ids before submitting more work. A busy card no longer holds up another card's queue.
- `berth fit` and the gateway treat a multi-card engine as blocked when any card it needs is in a VM.
- `berth fit` and the gateway recognize a card in a VM when an older single-card daemon reports it only on the status.
- A wrong key, a refused host or origin, an unknown card, a peer that does not answer and a prompt
  over the context window now reach an Anthropic client in the Anthropic error shape. (#382)
- A lease on several cards can start while an earlier request waits for its hours, or an
  aged batch request waits for space that no drain can free.
- A minimum turn uses activity since the latest grant or resume. Batch work needs a fresh
  idle reading at the grace period. Only a drain that can free enough room decides a juggle,
  and each winning model keeps its turn.
- After a missed metrics read, Berth no longer counts an engine's entire token history as new work.
- Berth no longer counts a model's earlier tokens again when a successful metrics response omits some counters.
- Router throughput no longer jumps when a model begins reporting counters or returns after a missed poll.
- The gateway test for queue position no longer races the lease timeout.
- A request refused by `berth queue drop` or a training lock can no longer take the
  card. A canceled wake stays parked until another request asks for it.
- Dropping a queued wake, or refusing it for training, ends that gateway request.
  A later wake of the same lease no longer sends the old request to the engine.
- A gateway wake ends when the runner releases the lease or parks again. If the
  runner was ready and refused the drain, the request can now continue.
- A single-card request that times out or disconnects while Berth is sending a wait
  notification no longer keeps its place in the queue or locks the card for training.

## [v0.8.1] - 2026-12-27

### Added

- The llama.cpp reader handles router mode with `type = "llamacpp"`. When unscoped `/metrics`
  answers 400 and `/props` reports `role: router`, Berth reads `/v1/models` for liveness and
  polls each loaded model with autoload disabled. It sums child counters, tags slots with the
  model ID, sets the engine window to the largest window among loaded models, and keeps an
  empty router online. (#409)
- Engine `aliases = { assistant = "router-strata" }` gives a client a stable model name when
  the gateway changes backends. Both names appear in `GET /v1/models`, and the gateway accepts
  the alias for waits and inference. It sends the selected engine the target model name in
  place of the alias. An alias must name a model in the same entry's `serves` and cannot point
  to another alias. (#382)

### Fixed

- A GPU booking keeps its requested start and end instants when the clocks go back, so two
  runs in the two occurrences of the repeated hour no longer clash. (#410)

## [v0.8.0] - 2026-12-23

### Added

- `[daemon] reattach_window` in `berth.toml` sets how long a starting daemon holds new
  grants while runs from the last daemon are due back. `--reattach-window` still overrides
  it. (#300)
- `container` on a `[[claim]]` matches the container a process runs in, by globs on the id its
  cgroup names: `lxc:101` for a Proxmox LXC container, or a docker, podman or containerd id
  (`"3f2a9c1b0d4e*"` for a short one). Linux only. (#128)
- Each gateway response carries an `X-Request-ID`, and so do the engine's request and the gateway's
  log lines for it. A queued start leaves the line when its last client disconnects, and
  `docs/gateway.md` describes timeouts and cancelled requests. (#382)
- `berth doctor` checks the config, berthd, the driver, permissions, systemd, cgroups, ports and engines, and says
  what to do about each fault. `berth report` writes that result, the status, the events and `berth.toml` to a
  directory with names, paths and keys hidden. (#383)
- Releases carry deb, rpm and Arch packages for amd64 and arm64, and a container image at
  `ghcr.io/t-crypt/berth`. The host binary stays the recommended install. `berth update`
  leaves a binary that a package installed alone and names the file to install, and
  `berth service status` and `uninstall` see the units a package ships.

### Changed

- Berth is beta. Linux with NVIDIA is the supported path; AMD, Windows, multi-GPU and VFIO
  stay experimental.

### Fixed

- A log line or error about a missing engine key no longer repeats the value of `api_key_env`, so
  a key pasted there by mistake stays out of the logs. The line names the engine and the setting.
- A small request no longer drains a second engine for memory that the driver is about to free.
  When a process ends, the card's total can count its memory for about a second longer than the
  process list does. berthd now treats that memory as on its way back for up to 5 s: it drains
  nobody for it and grants nothing against it. (#397)
- `berth run` takes over an engine whose own `berth run` was killed, when it starts the same
  command. Before, the new run waited on its own engine until it gave up, and llama-swap or
  another supervisor repeated that without end. (#300)
- A run that started while berthd was down gets its lease only when the card shows the engine
  there, or room for it. Before, berthd leased a full card to an engine that held nothing.
  Reported with a reproduction by @azrael-229. (#300, #384)
- A whole-card grant waits when unleased work leaves less than 512 MiB free, and the wait
  reason names the squatters, instead of starting an engine that dies on a full card. (#389)
- A `--fail-closed` drain that cannot prove a slot or job boundary no longer leaves its lease
  `draining` for good. A `/slots` body cut by the read deadline, and a connection that is refused
  or not there yet, now wait and read again like a clean timeout. A genuine refused drain returns
  the lease to `active` (`lease.drain_refused`), and berthd asks again after 30 s. (#386)
- `berth service install` creates `~/.config/systemd/user` on an account that has none.
- The re-attach window no longer ends silently. When it ends with runs still due, berthd logs
  a warning with the number of runs and the window length. `docs/leasing.md` names the
  `--reattach-window` flag. (#300)

## [v0.7.0] - 2026-12-07

### Added

- `front = "127.0.0.1:PORT"` on a `[[engine]]` entry gives an engine the gateway starts the same
  door `berth run --front` gives a llama-swap model. With `park = "checkpoint"` and
  `{{BERTH_PORT}}` in `start`, a request to the front waits on Berth while the engine sleeps, and
  the gateway resumes the parked lease before it forwards. `front` is refused on a `type =
  "comfyui"` entry.
- The gateway proxies the Anthropic messages and Responses APIs unchanged: `POST /v1/messages`,
  `POST /v1/messages/count_tokens` and `POST /v1/responses`, plus their `/cards/{card}` forms. It also
  accepts the node key in `x-api-key` as it does a bearer token, so Claude Code needs no translation,
  and deletes that header before proxying.
- `GET /system_stats` and `GET /object_info` (and `/object_info/CLASS`) proxy to ComfyUI on the
  gateway's keyed port, as `/queue` does.
- The gateway refuses a request whose prompt cannot fit a live engine's reported context window.
  When the prompt text is longer in bytes than the window, it asks the engine to count the prompt
  with `POST /tokenize`, and answers 400 with code `context_exceeded`, naming the counted tokens
  and the window, instead of forwarding the request for the engine to fail late. A tokenize error
  passes the request through, and a window of 0 (unknown) never refuses.
- berthd raises one `alert.raised` event and one notification when a model answers more than half of
  its requests with a 5xx over 10 minutes (at least 20 requests), and clears it when the model
  recovers. It checks the in-memory request log once a minute and keeps the state in memory.

### Changed

- A batch waiter that waits longer than 10 minutes now ranks as interactive for ordering and drain decisions, so a
  stream of interactive requests cannot starve it forever. When the swap book has measured the waiter's engine
  start, the limit is 4 times that start when it is longer than 10 minutes. `berth why` and `berth events` show a
  `lease.promoted` event with the wait that aged it. Aging never lifts a waiter over a foreground, hold, pinned or
  training holder, and `min_turn` still protects a holder. Set `age_after` under `[priority]` to a fixed limit, or
  to `"0s"` (or a negative value) to turn aging off. With no key, the limit is automatic. An aged batch waiter
  ranks as interactive, so it can drain an interactive holder through the normal equal-priority rules. Aging
  changes the order only: an aged batch waiter keeps its batch class for the `preempt_after` ceiling. An aged
  waiter that no drain can help no longer blocks a later waiter that fits beside the holder.
- A drain for a strictly higher-priority request now waits at most 2 minutes for the holder's request boundary,
  then stops the engine through the normal ladder (drain URL, SIGTERM, SIGKILL). Before, a batch job that kept its
  engine busy held the card until the waiter's `--wait` ran out. A batch request or ComfyUI job still running after
  2 minutes is cut off. To keep the old behavior, set `preempt_after = "0s"` under `[priority]`. Equal-priority
  drains, holds, pinned leases and trainings get no ceiling, and `min_turn` still protects a holder first. A
  ceiling that arrives while a drain already runs (a window closed, or an equal-priority handoff started it)
  tightens that drain in place, measured from the start of its boundary wait, instead of being lost.

### Fixed

- A drain no longer writes KV snapshots to disk before it parks. A checkpoint or a llama.cpp-style offload keeps
  the prompt cache in RAM, so the snapshot was wasted; it now runs only when the park is refused, fails, or is not
  offered. An evicted parked engine still saves before it stops, unless it is checkpointed and cannot answer.
- A stop signal sent to `berth run` right after its grant no longer kills the wrapper and leaves the engine
  running without it. The wrapper told berthd it was attached before its signal handler was installed; it now
  attaches only after the handler is in place.
- On the Anthropic messages routes, a start failure and the other gateway errors use the Anthropic
  error shape, as a JSON body and as a stream error event, so an Anthropic client reads them. The
  OpenAI routes keep their shape, and the berth reason code stays in the message.
- The gateway answers 413 for a request body over 256 MiB instead of cutting it and reporting a
  missing model. A body that is not valid JSON now gets its own message, apart from a body with no
  model. (#360)
- The gateway's page-cache prefetch no longer adds reads when the machine is short of RAM. It does not
  start when `MemAvailable` minus the files' total size is below the gateway's headroom floor, or when PSI
  memory `full avg10` is above 10 percent. It stops between files when that figure crosses 10. A machine
  without PSI or `MemAvailable` keeps the old behavior. Set an engine's `prefetch = []` to turn its prefetch
  off.

### Documentation

- The README compares Berth with llama-swap in a short table: the whole card, the driver check,
  stowaway reports, ComfyUI, holds and claims, priorities and re-attach.

## [v0.6.2] - 2026-12-05

### Added

- `settle = "5s"` on a `[[claim]]` hold makes the process last that long before the hold drains
  anyone. A screenshot script or a launcher probe that runs for a few seconds no longer takes the
  card from its holder. (#337)

### Fixed

- A headless `gamescope --backend headless`, the way a capture or CI harness runs it, no longer
  holds the card through the built-in gamescope claim. (#337)
- A berthd that restarts now sees a live `berth run` or `berth train` engine, even when its wrapper
  has not yet noticed the lost socket. Before, it could grant a second whole-card lease onto that
  engine. (#354)
- `go test ./internal/cli` on a Windows machine with Berth installed no longer deletes the installed services'
  launchers (`units\*.vbs` in the state directory). Three service tests ran a real uninstall or install against
  the user's own state directory instead of a temporary one. (#351)
- On Windows, `berth service install --notify` no longer opens a console window at logon. The Run key started
  `berth.exe notify` itself, a console program, and closing that window ended the tray. It now starts the tray
  through the hidden launcher the other services use, and its output goes to `logs\berth-notify.log`. Run the
  install again to replace an older Run value. (#344)
- A streamed request whose engine never got the card now ends with an error a client can read. The gateway sent
  the error object and `[DONE]` as one server-sent event, so a client read the two lines together, failed to parse
  them and reported "malformed server-sent event JSON" instead of the reason. They are now two events. (#346)

## [v0.6.1] - 2026-11-15

### Fixed

- The gateway no longer sends a request to an engine whose lease is draining, parking or releasing. It holds the
  request until the lease is active again, or gone and the engine is started anew. Before, Strata took a request
  in the seconds it spent stopping and ended it with 0 tokens.
- A minimum turn (`--min-turn`) now protects only a lease whose engine has served a request. An engine started by
  a health probe or a warm-up, read up and idle with nothing served, no longer keeps the card for its full turn
  while a real request waits.
- An engine that reports no in-flight figure (no processing gauge, no `/slots`, no queue) now reads as unknown
  instead of idle. Before, an NInfer build without `/slots`, or Ollama, read idle while it served, and a juggle
  handed its card over as if no request were running. `berth status --format json` shows the new
  `in_flight_reported` field per engine.
- On a phone narrower than 340 pixels, the SCHEDULE label in the harbor's bottom tab bar no longer runs into the
  labels beside it.

### Documentation

- The README and the harbor guide show the SCHEDULE tab, and the harbor screenshots are new.

## [v0.6.0] - 2026-11-14

v0.6.0 gives each card a schedule and makes Berth explain its choices. `berth schedule` books an engine's hours,
a priority change or downtime up to 14 days ahead, agents book their own runs through the gateway, and the
harbor's SCHEDULE tab shows the week. `berth train` runs a training that nothing automated can interrupt.
`berth fit`, `berth contract`, `berth queue` and `berth why` say where a request would run, what an engine costs,
who is next and why a lease waited or was drained. The event log now survives restarts. It was tagged first as
`v0.6.0-rc.1`.

### Added

- `berth why ID` tells one lease's story in plain words: when it asked for the card, each reason it waited, the
  grant, each drain and who it was for, the release, and the berthd restarts it lived through. `berth why ENGINE`
  reads that engine's newest lease. A lease berthd still holds ends with where it stands now, and one a restart
  cut off names the lease its engine re-attached as.
- berthd keeps its event stream in `events.jsonl` in the state directory (`--events`, `""` for memory only). A
  restart reads the last 1000 events back, goes on numbering after them, and goes on with the lease numbers, so
  `berth events --since N` and `berth why` read across restarts and deploys. The file moves to `events.jsonl.1`
  at 8 MiB. Each start is a `node.started` event that names the version.

- A schedule for each card, up to 14 days ahead. `berth schedule` shows what holds each card, the waiters in grant
  order and every booking. `berth schedule book` books an engine's run (it goes first, runs at the booking's
  priority, and keeps the card against everything but a hold), a priority change for set hours, or downtime (no
  new work, holders drain at the start). `move` and `cancel` change a booking, and `--days` and `--earliest`
  repeat one or find free hours. Hours nobody booked run by priority, then arrival, as before. berthd keeps the
  bookings in `schedule.json`.
- The gateway's `GET`, `POST`, `PATCH` and `DELETE /v1/berth/schedule` let agents and devices read the scheduler
  and book, move or cancel their own runs. Downtime and priority changes stay the operator's.
- The harbor's SCHEDULE tab: what runs and waits now, a 7-day board of 24-hour tracks with every booking to the
  minute, each engine's window and the live holder, and a list of bookings. A paired device books by clicking an
  empty hour and moves or cancels a booking by clicking it. Each booking form says what the booking will do before
  you save it.

- `berth train --as NAME [--gpu CARDS] -- CMD` runs a training or fine-tune that nothing automated can interrupt.
  It takes the whole of each card it names, waits for them with no deadline, and keeps them until the command
  exits. While it holds a card or waits for it, berthd refuses every other request on that card at once: gateway
  requests, `berth run`, llama-swap models, scheduled jobs and `berth hold`. Clients get the refusal right away
  instead of waiting out their timeout. A second `berth train` waits in line and starts when the first one ends.
  Other cards keep serving. `berth train` refuses to start without berthd, and `berth status` shows the lease as
  `hold,pinned,training`.
- `berth train --exclusive` also locks the card in the driver on Linux with an NVIDIA card. It puts the granted cards
  in exclusive-process compute mode for the run's life, so a program that opens CUDA without Berth cannot open
  them, and puts them back to the default mode when the run ends. It needs a sudo rule for `nvidia-smi -c`, and
  refuses to start without one, or when another compute process is already on the card.
- A `berth train` run keeps its lock while berthd is away. With berthd down, `berth run` refuses to start an engine
  while a training runs on the node, instead of starting it without a lease. A berthd that starts while a training
  runs refuses every other request until the training re-attaches, with no time limit, where other engines get
  15 seconds.

- On Windows, `berth notify` is a tray icon in the taskbar. Its notifications are Windows' own toasts, and a click
  opens the harbor. The tooltip shows the latest event, and keeps it after explorer restarts. The menu opens the
  harbor, turns the toasts off and on, lists the last 10 events and quits. `berth service install --notify`
  starts it at logon for the current user ([#186](https://github.com/T-Crypt/berth/pull/186)).
- `POST /v1/berth/yield` lets a ComfyUI node that calls an LLM in the middle of a job give the card to that LLM
  and take it back. Before, the LLM's drain of ComfyUI waited for the job to end, the job waited for the LLM, and
  neither moved until the node's call timed out. The node frees ComfyUI's models in-process and yields. The drain
  then parks ComfyUI as it would between jobs, the LLM runs, and `{"end":true}` answers once ComfyUI holds the card
  again. A yield runs out after its seconds (300 by default), so a node that dies mid-yield cannot leave it on
  ([#299](https://github.com/T-Crypt/berth/issues/299)).
- `learn_size = true` on an engine entry, or `berth run --learn-size`, sizes the lease from the most that engine
  has been measured holding plus 512 MiB, in place of the whole card. Engines that fit together then share the card
  without anyone typing `needs_mib` or keeping it up to date. An engine not yet measured takes the whole card, and
  the grant line in `berth events` names the size it used
  ([#311](https://github.com/T-Crypt/berth/issues/311)).
- `berth status` has a SCHEDULE table and the harbor a SCHEDULES panel. Each lists every engine that has a
  `window`, with its hours, whether they are open, and how long until they close or open. An engine shows before its
  window opens, and a `berth run --window` lease shows its own hours. The status JSON carries the same rows as
  `schedules`, and each lease carries its `window`.
- `berth contract ENGINE` prints one engine's terms in one place: its priority, the VRAM a lease asks for, the last
  run's measured peak, the RAM it needs and holds parked, its minimum turn and window, and how long a switch to it
  takes from each tier. Each number says whether berth.toml declares it, Berth's default applies, Berth measured
  it, or nothing is known. ENGINE can be an `[[engine]]` name, a discovered engine, or a llama-swap model's
  `berth run --as` name. Without berthd it prints the declared terms. The status JSON's `footprints` now carry each
  engine's `hot_peak_vram_bytes`, `ram_peak_bytes` and `parked_ram_bytes`. A llama-swap model whose last-run
  figure sits on its group's entry is now listed under its own name too. A llama-swap model has no berth.toml
  entry, so its priority and minimum turn come from its last run's lease, which carried the flags on its
  `berth run` line. Its last peak is the most a run under its name held. The footprint entry carries them as
  `priority` and `min_turn_s`.
- `berth fit NAME` says where a request for an engine or a model would run right now and what the start costs. It
  ranks each candidate by path: already running on the card, a resume from RAM, a free card, a drain of the holder,
  or blocked by a VM, a cordon or a pinned lease. Each candidate names its reason, the tier its weights sit in, and
  the switch time the gateway measured from that tier, or unknown. For a model, every engine that serves it is
  ranked the way the gateway picks one. A model that no `[[engine]]` names or serves, such as a llama-swap model, is
  found the way the gateway finds it, on a live engine whose `/v1/models` lists it. `--explain` lists every
  candidate. It is read only, and the gateway now picks through the same ranking.
- `berth queue` lists the waiters in the order berthd will grant them, with their lease IDs. `berth queue bump ID`
  moves one to the front of its priority class, `berth queue prio ID batch|interactive|foreground` moves it to
  another class, and `berth queue drop ID` refuses it now. Holds and trainings cannot be changed this way. Each
  change is a `lease.queue_override` event.
- The harbor's SWITCH tab has a QUEUE panel. It lists the waiters in grant order, and a paired device gets FIRST, a
  priority picker and DROP on each one. These buttons go from the harbor straight to berthd, never through the
  gateway, because agents hold the gateway's API key and a queue change is the operator's to make.
- A gateway request whose start times out (`not_ready`) while its lease is still in line for the card says where
  it stands. The 503 carries `X-Berth-Queue-Position` and, when berthd has measured the starts ahead,
  `X-Berth-Start-Estimate: N; lower-bound`. `Retry-After` is the larger of the estimate and 30 s. The estimate
  leaves out the holder's time left, so it is a minimum, not a promise.
- `berth wire llama-swap` names each llama-swap group where llama-swap swaps two or more wired models itself.
  There llama-swap unloads the old model before Berth sees the request, so `min_turn`, the engine ranking and the
  juggle guard never apply between them. The JSON carries the groups as `swapping`. The llama-swap section of
  contrib/INTEGRATION.md shows the `swap: false` group and the `healthCheckTimeout` that let Berth decide the turns.

### Fixed

- A drain that arrives while a parked engine is still loading back no longer stops it. `berth run` now waits for
  the resume to finish, then parks or drains as usual. Before, the park call reached the engine in the middle of
  its load, the engine answered 409, and the run fell back to stopping it. That cold-started the LLM on its next
  request and could leave it marked unresponsive ([#275](https://github.com/T-Crypt/berth/issues/275)).
- The swap bench (`contrib/bench/swap`) no longer reports `OUTPUT IDENTICAL yes` for thinking models that ran out
  of tokens before answering. It now compares the reasoning a model streams as well as its answer, prints
  `n/a (empty)` when every run came back empty, asks for 256 tokens by default (`-max-tokens`), and can ask the
  model to skip its thinking (`-no-think`).
- A subcommand's help and error hints name its group. `berth engine show --help` printed `berth show`, which is no
  command, and a bad flag said to run `berth show -h`.
- A berthd restart no longer gives every running engine a fresh minimum turn. `berth run` now tells the new berthd
  how long its engine had held the card, and the re-attached lease goes on with the turn it was in. Before, each
  deploy reset the TURN column to the full `min_turn` and kept waiters out for that long again.
- `berth wire llama-swap` now finds a `berth run` line with a flag written before `--as`, such as
  `berth run --min-turn 5m --as qwen ...`. Before, it took the model for unwired, and `--write` added a second
  `berth run` in front of the first.
- `berth wire llama-swap --write --update` keeps the words before the berth binary on a `berth run` line, such as
  a wrapper script or `env FOO=1`. Before, it rewrote the line from the berth binary on and dropped them.

- A model that fills the card no longer loads beside a parked engine it cannot fit next to. Berth granted any
  whole-card engine the card beside a parked residual under `residual_max_gib`, so a 23.4 GiB model on a 24 GiB
  card started beside a kept-up ComfyUI's 768 MiB context and failed to load. Berth now remembers the most each
  engine has held, by its own name inside a llama-swap group, and evicts the parked engine first when that, plus
  512 MiB the load needs past its measured peak, does not fit beside it. A smaller model still loads beside it,
  and an engine never measured is granted as before.

### Changed

- An engine left without a lease after berthd restarts now tells you whether its `berth run` can still re-attach
  it. The squatter line in berthd's log carries `berth_run=alive` or `berth_run=exited`. A request refused behind
  its own engine's orphan adds "its berth run (pid N) has exited, so nothing will re-attach it", or "is alive and
  has not re-attached". Before, the two cases looked the same, and only the wrapper's stderr could tell them
  apart ([#300](https://github.com/T-Crypt/berth/issues/300)).

## [v0.5.0] - 2026-11-08

v0.5.0 puts the switchboard on a phone and lets one node send a request to another. The harbor's SWITCH tab
switches a card to an engine, stops its holder and loads one llama-swap model from a paired device. A `[[peer]]`
entry names another node's gateway on the tailnet, and a model no engine here serves goes to the first peer that
lists it. `berth batch` keeps the card on one engine for a run of jobs, a lease window keeps work to the hours you
set, a model split unevenly over two cards reserves a size per card, and park admission keeps room for the RAM a
render will take back.

### Added

- `berth batch ENGINE` and `POST /v1/berth/batch`: keep the card on one engine for a run of jobs. While the batch
  lasts, no waiter but a hold drains the engine, and the engine takes the card the way a switch does when it is the
  one waiting. The batch ends by itself once the engine has had no job running or queued for `--grace` (30 s), or
  after `--max` (4 h). An agent that queues forty images on ComfyUI no longer gives the card to its own chat model
  between images, and one image still goes back and forth as before. The ComfyUI skill tells agents when to use it.

- On Linux, a parked engine is first in line for the OOM killer: its processes get `oom_score_adj` 1000 while
  parked, and their own scores back on resume. When RAM runs out anyway, the kernel or earlyoom kills the parked
  copy and not the render on the card.

- `[[peer]]` in `berth.toml`: another node's gateway on the tailnet, with its key in an owner-private file. A
  request for a model no engine on this node serves goes to the first peer that lists it, and `GET /v1/models`
  lists the peers' models under their names. Each node's berthd still leases only its own cards. The peer URL must
  be a `*.ts.net` name, a tailnet address or loopback. docs/gateway.md has the section "Models on another machine".

- Park admission keeps room for the RAM the card's holder and its waiters will take back. Berth reads each running
  engine's peak RAM from its scope and remembers the most any run of that engine held, so a ComfyUI render between
  stages, or a render waiting for the card, no longer lets a 30 GiB engine park into RAM the render needs a minute
  later. The refusal names the engine the RAM is kept for.

- `berth unpark ENGINE` and `berth unpark --all`: drop a parked engine from RAM now instead of at its ttl, for a job
  that needs the machine's RAM. Only parked engines are touched; nothing parked is no error. `berth park off|on|status`
  switches RAM parking off for every card (evicting what is parked) and back on; `berth status` carries `park_off`
  while it is off. The switch lives in the daemon, so a restart starts with parking on. docs/gateway.md has the section.

- `needs_mib = [18000, 6000]` on an `[[engine]]` entry with `gpu = "gpu0,gpu1"`, and `berth run --needs-mib 18000,6000`:
  a size per card, in the order the cards are named, for a model split unevenly across cards (llama.cpp
  `--tensor-split`). Each card's share of the lease reserves its own size, so the room left on the lighter card can
  serve another engine. One value still sizes every card. A berthd from before this release reads only the largest
  size and reserves it on every card. docs/leasing.md has a new section on splitting one model across cards.

- `window = "23:00-07:00"` on an `[[engine]]` entry, and `berth run --window 23:00-07:00`: a lease window, for
  work that should only run in cheap hours. berthd grants the lease inside them and drains its holder when they
  close, at the same boundary as any other drain. A run that asks outside its window, on one card or several,
  waits for it with no deadline unless `--wait` sets one, holds up no waiter behind it, and `berth status` says
  when the window opens. A gateway background engine is not started outside its window at all. A window needs a
  lease that can be asked back, so it goes with neither `--pinned` nor `--priority hold`.

- `berth gateway --harbor URL` redirects the gateway's `/gui/` index and `/` to `URL/#switch`, so an old bookmark of the
  engine list lands on the harbor's SWITCH tab. The per-engine wake pages, their state endpoints and the wake POST keep
  answering, so a bookmark of one engine's web UI still opens its wake page. Without the flag, `/gui/` is the index
  page.

- The harbor's SWITCH tab loads one llama-swap model: a paired device taps LOAD on a model that is not loaded, and
  the model shows loading until llama-swap reports it ready. The gateway's new `POST /v1/berth/load
  {"engine","model"}` does it by asking llama-swap for the model's `/upstream/MODEL/health`, since llama-swap has
  no load call of its own. The board's models carry `loading`, and its engines their `type`.

- The harbor has a SWITCH tab: each card with its state, holders and cordon, and every engine with its state
  and models. A device paired with `berth pair` can switch the card to an engine or stop the engine that holds
  it, from a phone. A pinned holder shows PINNED and has no stop. On a machine with several cards a picker
  narrows the engines to one card. A paired device can pair another phone from a QR code. The harbor sends the
  gateway's own board, switch and stop with the node's API key, so `berth gateway` must run; `berth harbor
  --gateway` and `--key-file` name them when they are not in the default place.

### Fixed

- An engine that `berth run` started while berthd was not up yet, as a service that starts beside berthd at boot
  can be, is now leased once berthd answers. Before, it stayed unprotected until it exited, and berthd counted it
  as a squatter. The run keeps dialling as it does after a daemon restart, and the new daemon holds new grants for
  it in the same 15 s window.

- An engine stopped by a SIGTERM or SIGINT sent to it directly, as `kill PID`, a stop script or Ctrl+C sends,
  no longer shows as unresponsive (LATCHED) in `berth status` and the harbor. It shows as offline, as an engine
  Berth or its supervisor stopped already does. One killed by SIGKILL or any other signal still shows as
  unresponsive, as a crash does.

- berthd logs a refused re-attach with the engine, the PID and the reason. Before, the reason went only to the
  wrapper's stderr, so an engine that lost berthd and never came back left no trace in the daemon's log. A request
  that cannot fit because an unleased run of the same engine holds the card now says so in its refusal, with the
  run's PID, so a client that retries can stop the orphan instead of asking again forever (#300).

## [v0.4.1] - 2026-11-01

Each card on a machine with several now has its own gateway URL, `/cards/CARD/v1`, and one model can be served
on more than one card. A plain `/v1` request goes to the card that costs least to reach. `berth cordon gpu1` takes
a card out of rotation while the others serve, and the gateway's `/gui/` page names each engine's card.
`berth hold --gpu`, `berth vfio run --gpu` and `gpu = ...` on a `[[claim]]` hold only the cards they name. An
engine can run under a systemd slice, the harbor shows the claims that match now, and an engine Berth stopped
no longer shows as unresponsive.

### Added

- `GET /v1/berth/board` names the cards each engine's entry runs on (`cards`), and each card's base URL on the
  gateway (`base`) and whether it is cordoned. On a node with several cards, the gateway's `/gui/` page names each
  engine's card, so launching the copy of a model on gpu1 picks that card from a phone.
- `berth cordon CARD` stops new grants on a card, holds aside, while the node's other cards serve; `berth uncordon
  CARD` lifts it. What holds the card keeps running. Waiters say the card is cordoned, `berth status` marks it
  `CORDONED`, and the gateway treats it as out of reach: no background engine starts there and a ComfyUI job for it
  queues. A berthd restart clears the cordon.
- Each card has its own base URL on the gateway, `/cards/CARD/v1`, named by the card's name or PCI address. A
  request through it only reaches engines on that card, and `GET /cards/CARD/v1/models` lists only theirs. One
  model can now be served on several cards, one engine entry per card, and `berth config check` still refuses two
  entries that serve it on one card.
- A plain `/v1` request for a model served on several cards goes to the card that costs least to reach: the engine
  that is up, then one parked in RAM, then a free card, then a card whose holder drains, and last a card a VM or a
  pinned lease keeps. Cards of the same rank go to the first entry in `berth.toml`.
- `gpu = "gpu1"` on a `[[claim]]` holds only the cards it names, as `berth run --gpu` names them, on a node with
  several cards. Engines on the other cards keep running, and the gateway starts background engines there. A
  claim without `gpu` still holds every card. `berth config check` refuses a bad card name and a `gpu` on a
  `track` claim. A name the node does not have is logged when berthd starts, and that claim holds every card.
- `berth hold --gpu CARD` and `berth vfio run --gpu CARD` name the card on a node with several. `hold` takes a
  comma list for one hold on several cards, and `vfio run` takes one card. Before, both always took the node's
  first card. Without `--gpu` they still do.
- `slice = "NAME.slice"` on an engine entry, or `berth run --slice NAME.slice` (which wins), starts the engine's
  transient scope under that systemd slice on a Linux user manager: the slice unit's resource policy, CPU, memory
  and swap limits, applies to the engine and everything it forks, not only to the wrapper that asked for the card.
  `berth config check` refuses a slice name no unit can take. An entry with no slice starts its scope exactly as
  before, on every platform.
- The harbor's card tab has a CLAIMS panel: the claim rules matching now, as `berth claims` lists them. A hold
  names its lease or says it is waiting, a track gives the card memory it names, and on a machine with several
  cards each row names its card. Before, a tracked app such as OBS did not show in the harbor at all.

### Changed

- The harbor's About tab is rewritten for v0.4. It leads with the node's version and links to the docs,
  changelog, issues and source, adds a section on machines with several cards, and drops the list of planned
  features that had shipped or changed. Its sections are cards in two columns on a wide screen, with the same
  section rail as the other tabs.
- The harbor header no longer clips the ADVANCED switch or cuts its tagline off: below 1600 px the tagline
  and the "& REQUESTS" half of the engines tab are hidden. On a phone an alert's message wraps instead of
  ending in an ellipsis, with its time on its own line.

### Fixed

- An engine that Berth stopped no longer shows as unresponsive (LATCHED) in `berth status` and the harbor. A
  drain, `berth stop`, a wake that failed or a stop signal from a supervisor such as llama-swap ends the engine on
  purpose, and it now shows as offline, as an engine that exits 0 already did. An engine that exits non-zero on
  its own still shows as unresponsive.
- A harbor link to a section, such as `#sec-library` from the engines tab's rail, opened the card tab on a
  reload. It now opens the tab that holds the section and scrolls to it.

## [v0.4.0] - 2026-10-29

One berthd now governs every card on a machine. `berth run --gpu gpu1` puts an engine on one card,
`--gpu gpu0,gpu1` holds one lease on several, and `berth run --pinned` keeps a training run's cards. The gateway,
`berth status`, `berth notify`, `/metrics` and the harbor name the card, and one card can go to a VM while the
others serve. Engines with no offload call of their own, llama.cpp and NInfer included, park in RAM through
`cuda-checkpoint`. `whole_machine = true` is for an engine such as Strata that needs the card, the RAM and the CPU,
so nothing parks beside it. A Docker Compose project runs as one engine
([#172](https://github.com/T-Crypt/berth/issues/172)). An engine that can shrink a cache can lend part of its card
and keep serving (experimental, [#189](https://github.com/T-Crypt/berth/issues/189)). berthd uses less CPU, and the
AMD probe no longer stops berthd on a desktop session ([#196](https://github.com/T-Crypt/berth/issues/196)).

### Added

- The harbor names the model each lease serves on its card's panel: the model its engine reports loaded or ready, or
  the engine name when it reports none. A lease on several cards shows on each with its card list (`on gpu0..gpu4`
  when the cards are consecutive, else `on gpu0,gpu2`). A card with one lease reads as before plus the model name.
- `whole_machine = true` on an engine entry is for engines that need the card, the RAM, the CPU and the disk to
  themselves, such as Strata. While one waits, berthd stops the engine it drains instead of parking it, and evicts
  any parked engine before the grant. A Strata started beside a parked ComfyUI lost the 0.5 GiB its CUDA context
  kept on the card, and one started beside a checkpoint-parked NInfer found 20 GiB of RAM free for its 40 GiB of
  experts.

- `/metrics` is per card. GPU memory series gain a `card` label, and each card reports its baseline, utilization,
  temperature, power, power limit and fan speed when the driver gives them. Leases, the queue and stowaways count
  per card, `berth_lease_used_bytes` shows what each engine holds, and `berth_build_info` carries the version.

- docs/leasing.md has a section on training runs. One `berth run --pinned` lease across several cards keeps all of
  them from a foreground run, a game's hold and another multi-card lease, and it survives a berthd restart. The
  `--pinned` help no longer says it is only for apps.
- On a Proxmox VE host, a GPU process inside an LXC container shows as a stowaway named by its container,
  `lxc:101 (ollama)`, where it showed as a bare PID. Berth reads the VMID from the process's cgroup (`/lxc/101/...`)
  and the name from the `hostname` in `/etc/pve/lxc/101.conf`. That file is readable by root and `www-data` only,
  so a berthd running as a normal user shows `lxc:101` alone. LXC's `lxc-start` monitor is not a container, and
  Docker inside an LXC still resolves to the Docker container (#128).
- `berth wire llama-swap --wait DUR` writes `--wait` on every model's line, so a batch request can queue
  behind a long foreground lease instead of giving up after berthd's default 120 s (#231).
- `berth run --as NAME` with no command runs the `start` of NAME's entry in `berth.toml`, as the gateway does, so
  a configured engine no longer needs its command typed again. An entry matched only through `--group` never lends
  its `start`, because that is the group's engine (llama-swap), not this one. azrael-229 asked for it (#232).
- `[squatters] allow` in `berth.toml` lists process names that are never squatters, as `berth daemon --allow`
  does. A unit or scheduled task from `berth service install` had no way to pass `--allow`, so on a desktop a
  browser or a terminal kept the card from ever being free and background engines never started. The flag still
  replaces the list when given (#172).
- One lease across several cards: `berth run --gpu gpu0,gpu1`, or `gpu = "gpu0,gpu1"` on an engine entry. berthd
  grants the lease on every named card at once, only when each one fits, and holds no card while it waits for
  another. The engine starts with `CUDA_VISIBLE_DEVICES` listing the cards' UUIDs in the order named, and its
  memory on those cards counts as the lease's instead of showing as stowaways. A drain on any card stops the engine,
  its exit frees every card, and a berthd restart re-attaches it to all of them under the same lease. A lease on
  several cards cannot park or lend yet (#189).
- An engine runs on the card it names: `berth run --gpu gpu1`, or `gpu = "gpu1"` on its `[[engine]]` entry (a
  PCI address works too). The lease goes to that card and stays there across a berthd restart. The engine starts
  with `CUDA_VISIBLE_DEVICES` set to the card's UUID, which berthd reads from `nvidia-smi` at startup, unless the
  environment already sets it. A gateway start passes the entry's card on. A run that names no card goes to the
  first card and its environment is left alone, so an engine split across two cards keeps both.
- One berthd can govern several cards (experimental). `berth daemon --gpu all` opens every card it finds, and
  `--gpu` also takes a comma list of indices and NVIDIA PCI addresses (`--gpu 0,0000:41:00.0`). Each card keeps its
  own leases, queue, drains and parks, so a foreground request on gpu0 never drains a holder on gpu1. The cards share
  one event log, one set of lease IDs and one park budget. A card is named `gpu` plus its index, or by its address
  when it is in a VM at startup. A running game holds every card, because Berth can't tell which card it will use.
  Alerts read the hottest and fullest card and name it. `berth status` adds a CARD column to the lease, waiting and
  stowaway tables when there is more than one card. The first card keeps the plain state files, and each other card
  writes its own (`usage.gpu1.json`).
- berthd runs its card as part of a node, the groundwork for one berthd governing every card on a machine. The
  status JSON names each GPU, lease, waiter and stowaway's card (`card`), every event names the card it happened
  on, and a client may name its card when it asks for one (`card` on the socket); a request that names none goes to
  the first card, as before. The node keeps one event sequence and one set of lease IDs for the machine. Nothing
  changes yet for a berthd with one card.
- `berth run` warns when a container it names on a lease has restart policy `always`, with `--container` or
  `--compose`. Docker restarts such a container when its daemon starts, even after a drain stopped it, so it comes
  back on the card without a lease after a reboot. docs/engines.md says which policy fits (#172).
- Pre-releases for testers. Work for the next release lands on the `next` branch and is tagged `vX.Y.Z-rc.N`, which
  publishes as a GitHub pre-release. The README's download link, `go install ...@latest` and `berth update` stay on
  the latest release. [Testing a pre-release](docs/prerelease.md) covers installing one and going back.
- `berth config check` warns when `[park]` turns eviction off: `floor_gib = 0` means Berth never stops a parked
  engine when RAM runs low, and a `pressure` of 100 or more is past anything `/proc/pressure/memory` reports.
  `--strict` fails on both (#193).
- Engines with no offload call of their own (llama.cpp, NInfer, any llama-swap model) park in RAM through NVIDIA's
  `cuda-checkpoint`: `berth run --park checkpoint --front 127.0.0.1:${PORT}` with `--port {{BERTH_PORT}}` in the
  engine's command. The front takes the requests llama-swap sends, waits for the ones in flight before the
  checkpoint, holds new ones while the engine sleeps, and asks berthd for the card on the first, so no request
  hangs on a checkpointed engine. A 23.1 GB NInfer comes back in 3.3 s instead of a 14 s reload. `park =
  "checkpoint"` on an engine entry is refused: a front is one run's address. docs/design.md is the model this and
  the coming lends, multi-card leases and networked nodes follow.
- Experimental: an engine that can shrink a cache lends part of its card to a sized waiter instead of being drained for it:
  `lend = "hook"` on the entry, with `lend_url` for an engine that serves the lend routes
  ([contrib/LEND-PROTOCOL.md](contrib/LEND-PROTOCOL.md)), and Strata's `/v1/vram` built in. The holder keeps
  serving while the borrower builds beside it. Berth grants the borrower only once a card read taken after the
  engine answered shows the memory free, and the lend stops counting against the holder at that read, never at
  the engine's word. The holder is asked for its memory back once the borrower's is measured gone, and only when
  the card has room for it again. A lend the engine refuses, or one the card has not confirmed within
  `--release-grace` (30 s), falls through to the park or drain that would have run anyway. Nothing is asked of a
  run that did not declare lend calls, of a pinned holder or a hold, or on an APU. This is the broker's decision
  and the wrapper's calls, and the wrapper keeps the ledger of what its run has lent. A lend the engine did not
  answer in time (its `503`) is treated as refused for that waiter, and the wrapper reads the engine's ledger
  (`GET /vram/state`) for 30 s in case it lands, then asks for that memory back at once. After a
  berthd restart the run re-attaches naming its open lend, so the new daemon counts the holder's budget less the
  lend and asks for the take-back once the card has room, instead of blocking waiters behind memory that is gone.
  `lease.lending`, `lease.lent`, `lease.returned` and `lease.lend_failed` name it on the event stream, and
  docs/gateway.md's Lending section states the rules.
- A Docker Compose project can run as one engine: `compose = "/abs/path/compose.yml"` on an entry, or
  `berth run --compose PATH`. The lease covers every container in the project, found with
  `docker compose -f PATH ps -q --all` on every poll (podman when docker does not answer), so a container that
  restarts under a new ID comes back to the lease. A drain runs `compose stop -t <grace>`, never `down`, which would
  delete containers and networks you own. The start command stays yours, and `docker compose -f PATH up` fits.
  `berth config check` refuses `compose` together with `container`, and a relative path.
  Container engines now work on Windows too, where `--container` was accepted and ignored. WSL2 reports no
  per-container VRAM. So while one container engine is the only one on the card, Berth charges it the WSL VM's
  measured GPU row whenever that row is larger than its `needs_mib`. With two container engines Berth cannot split
  the row, so each counts its `needs_mib` and the row stays a stowaway, counted once. Size `needs_mib` from your
  heaviest run. One operator's photo tagger measured 2.1 GiB on a small scan and 6.7 GiB on its biggest (#172).
  In `berth status --format json` and the harbor, a lease's `container` and `container_name` are replaced by
  `containers`, a list of full container IDs. A `berth run` started before an upgrade still attaches its container.

### Changed

- The harbor's page files carry an ETag for the build and `Cache-Control: no-cache`, so a reload answers 304 and
  sends nothing where it sent the whole page (about 300 KB) every time.
- berthd computes the request KPIs, token ledger and leaderboard at most once every 5 s, and once a minute while
  no request arrives. It computed them again for every status read, so each harbor poll copied and walked the
  whole 24 h request log (13 ms and 29 MB at 50,000 requests).
- berthd reads the process table with one reused buffer and parses only the parent, start time and name, and every
  card's broker shares one read per tick. The claims scan skips kernel threads' command lines. On a desktop with
  610 processes the table read went from 5 to 11 ms and 1.9 MB of garbage to 3 ms and 138 KB, and the claims scan
  from about 4.5 ms to 2.2 ms, each every 2 s.
- berthd and `berth service install` govern every card by default (`--gpu all`), where they took card 0. On a
  machine with one card nothing changes. On a machine with several, berthd now also watches the other cards, and
  a GPU process there without a lease shows as a stowaway on its card. Name an engine's card with `--gpu`, or keep
  the old behavior with `berth daemon --gpu 0`. A unit installed earlier keeps the `--gpu` it was written with.
- `berth daemon --help` and the service unit description now say berthd governs every card, not one.

### Fixed

- `berth notify` now dials berthd again when the socket is not up yet, at boot or while berthd restarts. It showed
  nothing more until it was killed, and it ignored SIGTERM, so `systemctl --user restart berth-notify` waited 90 s
  and then killed it.
- A `berth run` engine that exits 0 now shows as offline on the engines tab and in `berth status`. It showed as
  unresponsive with a red error until it ran again, the same as an engine that crashed. A non-zero exit still shows
  as unresponsive (#265).
- A switch from the wake page or `/v1/berth/switch` now wins the card when a request already started that engine
  and its lease lost a juggle. The switch did nothing, and the engine waited until the holder let go (300 s for a
  llama-swap model with ttl 300).
- A llama.cpp engine now shows its model, from `model_alias` in `/props`, and gets a leaderboard row from its token
  counters. llama.cpp keeps no request log, so the row's request count shows as `-`.
- Strata's requests now reach the token ledger and the leaderboard, each under the model the engine's `/health`
  names, so two Strata engines serving two quants get two rows on whatever port they run. Only llama-swap's
  requests were counted before. A Strata entry needs `type = "strata"`, because the `llamacpp` reader names no model.
- A checkpoint-parked engine (`berth run --park checkpoint`) now dies when it is stopped. Its CUDA calls block while
  it is parked, so the SIGTERM from llama-swap's unload or ttl could never end it. llama-swap then killed `berth run`,
  the lease freed, and the engine stayed alive holding its weights in RAM (35 GB for NInfer 27B). A stop signal,
  `berth stop` or an eviction now kills a parked checkpointed engine at once.
- On a machine with several cards the harbor draws the memory history against the sum of the scheduled cards,
  names the card on each board row and stowaway, and puts the lease ticket on its own card. Hidden tabs no
  longer run the header clock or poll for updates.
- On Windows, `berth service uninstall` stops the running berthd, harbor and gateway before it deletes their tasks,
  and `berth service install` over an existing install stops each task before it starts it again. A second
  `berth update` no longer fails when the previous `.old` binary is still running.
- On Windows, closing the console window or logging off now drains `berth run` and releases its lease, where it
  died with no drain. A finished engine no longer leaks its job handle, a stale job entry can no longer stop a
  later kill from reaching the process, and `berth gateway` starts each run in its own process group, so Ctrl-C
  in the gateway's console no longer drains engines the gateway meant to leave running.
- On a machine with several cards, one card passed through to a VM no longer reads as every card in a VM. Background
  engines and queued ComfyUI jobs on the other cards start again, the harbor marks only that card, and `berth
  status` prints the VM line for that card only. Each GPU in the status now carries its own `passthrough`; the
  status-wide field is set only while every scheduled card is in a VM.
- `berth status` and `berth claims` on a machine with several cards show a tracked app's memory from every card, name
  the cards it sits on, and label the memory column HOLDS, not CARD. The engine ranking counts every card's hours.
- `berth notify` names the card in its title (`gpu1: GPU passed to a VM`) on a machine with several cards, and no
  longer folds the same event on two cards into one note. Squatter and alert webhooks carry a `card` field.
- On a machine with several cards, a probe failure on one card no longer stops the gateway from starting
  background engines and queued ComfyUI jobs on the others. Each GPU in the status carries its own
  `probe_error`. A card berthd has never read grants nothing until its first good read, where a whole-card
  request could be granted on a card of unknown size. At startup, berthd exits only when no card can be read.
- `berth wire llama-swap --write --update` keeps the flags you added to a model's line by hand, such as
  `--needs-mib 14000` or `--wait 700s`, and rewrites only the flags wire writes. It replaced the whole line and
  dropped them without a word (#231).
- `berth wire llama-swap` on Windows finds the lines it wrote before. It recognised only a binary named `berth`
  after a `/` and read every backslash as an escape, so a second `--write` with `F:\AI\berth\berth.exe` wrapped
  each model again, and an update would have mangled a Windows path in a flag added by hand.
- A drain of a llama-swap model waits for the request in flight before it unloads the model. The line `berth
  wire` writes looked for `/slots` at llama-swap's root, which has none, so the drain found no boundary and the
  unload cut the request off. `berth wire` now adds `--drain-slots <api>/upstream/<model>`, where llama-swap serves
  each model's slots. `berth run --drain-slots` now keeps the URL's path and is checked before the unload URL is
  posted; it used only the URL's host before, which also defeated a hand-written path. Rewire with `berth wire
  llama-swap --config <file> --write --update`. `--update` also rewrites flags you added to the line by hand (#231).
  azrael-229 found it (#172).
- On a machine with more than one card, the gateway checks the card an engine runs on. A background engine
  waited for every card to be free, so a lease or a stowaway on gpu1 kept a background engine on gpu0 from ever
  starting. A queued ComfyUI job checked every card the same way. The engine page and the board listed every card's
  holders under each card, and the board now names each card (`card`). An engine's card is the one its `gpu` names,
  or the first card when it names none.
- `berth events` names the card on each line when berthd governs more than one, as `berth status` does with its
  CARD column. A lease across several cards printed the same line once per card, with no way to tell them apart.
  On a machine with one card the lines are unchanged. `--format json` carries the card on every event.
- `berth run --gpu` takes a card's PCI address when berthd picked its cards by index, as `--gpu all` (the
  default) and `--gpu 3` do. berthd recorded an address only for a card it was told to govern by address, so
  `--gpu 0000:09:00.0` was refused with "no card 0000:09:00.0 on this node". TacoTakumi found it on rc.4 (#189).
- berthd uses less CPU when idle. The claims watcher reads the process table every 2 s, and each scan now
  takes a third of the syscalls: 2.0 ms instead of 7.2 ms for 534 processes. The AMD probe reads the fdinfo of a
  process's GPU device files only, not of every open file, and walks the processes again only when the card's used
  memory moves or every 10 s. cygnal measured the AMD probe at about 15% of a core on a desktop with a browser and
  Electron apps (#196).
- `berth status`, `berth run` and the other commands find the user service's socket from a shell without
  `XDG_RUNTIME_DIR`, such as ssh. They looked in `/tmp/berth-<uid>.sock` while berthd listened in
  `/run/user/<uid>/berth.sock`, and reported berthd unreachable. When `XDG_RUNTIME_DIR` is unset, Berth now uses
  `/run/user/<uid>` if it exists (#196).
- The gateway forwards a request for a parked llama-swap model to llama-swap, and the model's front (`berth run
  --front`) wakes it. With one llama-swap model parked, the gateway counted all of llama-swap as parked and answered
  every llama-swap model with a 404 until llama-swap unloaded the parked one. A chat to a parked NInfer now wakes it
  in about 6 s instead of failing for up to five minutes.
- `berth run --front` picks the engine's port from 20000-29999. It took a port the kernel had just handed out and
  released, and the engine binds it only once its lease is granted, which can be minutes later. In that time any
  outgoing connection could take the port, and the engine failed to start. Ports below the ephemeral range are never
  handed out on their own, and the range stops below Kubernetes' NodePorts.
- A custom park hook (`park_url`, `resume_url`) sends `{}` with `Content-Type: application/json`. It sent an
  empty body, which Strata's `/v1/unload` and `/v1/load` refuse with 415, so a Strata entry could not park through
  them. The built-in vLLM and SGLang calls and the Berth park protocol are unchanged (#96).
- A resumed lease that is still waiting for the card counts against it only for the residual it holds, not for the
  whole card it asked for. Its weights are in RAM until its grant lands. A `berth hold` behind a resumed ComfyUI
  waited 1m44s with nothing to drain, because berthd still charged it ComfyUI's whole card. Such a waiter is now
  granted beside the residual, or the parked engine gives way first, exactly as beside any parked engine.
- The harbor library shows SERVED BY and EST. VRAM for a llama-swap model whose ID differs from its GGUF file's
  stem, such as `qwen-3.8-27b` for `Qwen3.8-27B-UD-IQ4_XS`. Berth reads the model file from the `cmd` in
  llama-swap's `/running` and matches the library row on that file before it tries the name (#197).
- The AMD probe no longer charges a process for purgeable VRAM, the buffers the kernel may reclaim. A GNOME
  desktop on the same card reported more resident VRAM than the card used, so berthd refused every reading and
  exited at startup. Purgeable bytes now stay in the card's baseline beside shared ones (#196).
- `berth service install`, `uninstall` and `status` print the error when they fail. They panicked instead, for
  example under a shell with no user-session D-Bus, where `systemctl --user` cannot answer (#196).
- Park admission counts the RAM a parked engine holds: the anon and shmem of its berth scope's cgroup, not its VRAM
  footprint. A parked ComfyUI was counted at 17.5 GiB while it held about 2.5 GiB, because its weights sit in page
  cache, which the kernel counts as available. Admission also subtracted parked RAM a second time from a reading that
  had already dropped by it. Both refused parks that fit. The next park of an engine now costs what its last park
  added: the RAM it grew by while it parked, since what it held hot was already out of the reading. A park still in
  flight now counts against the next one, so two engines parking at once cannot claim the same free RAM. A run with
  no berth scope still counts its footprint (#193).
- A lease that parks a second time gets the whole release grace for its own park call. It ran from the previous
  park's call, so a park that takes longer than one tick (a 23 GB `cuda-checkpoint` takes 5 s) was given up on at
  once, and the engine was left checkpointed while berthd waited for it to drain.
- A drain that arrives while the run is still parking the engine (`berth stop`, or berthd giving up on the park) is
  kept and acted on when the park ends, instead of dropped.
- `berth stop` stops a parked or parking engine. It answered "no running engine" before.
- A lend from a whole-card holder works on a card with a baseline, such as a driver's own memory. berthd counted
  the holder at the card's total, which already held the baseline, and then took the baseline off the card again.
  Once the card confirmed the lend, the waiter was still short by the baseline and berthd drained the holder it
  had just lent from, and a lend that did land was never asked back. A whole-card holder now counts what the card
  can hand out. Found and measured by TacoTakumi on a 4060 Ti with a 121 MiB baseline (#189).
- A lend where the engine gives a little less than asked, and the card's own free memory makes up the rest, now
  grants the waiter. berthd confirmed the lend from the driver's reading but granted from the engine's number, so the
  waiter was short by the gap and berthd drained the holder. Seen live with Strata on an RTX 4090: asked 3072 MiB,
  Strata freed 2939 MiB in cache segments with 406 MiB already free, and berthd drained it. The books now credit the
  room the card shows free (#189).
- A lend survives an engine that takes a while to answer. Strata finishes the answer it is streaming before it gives
  memory back, and berthd gave up on a lend 30 s after the ask while `berth run` waited 60 s for the engine, so a
  long answer turned the lend into a drain. berthd now waits the run's 60 s for the answer, and the 30 s grace for
  the card to show the memory free counts from the answer.

## [v0.3.6] - 2026-10-23

A parked ComfyUI now survives the two things that killed it: a client that renders on ComfyUI's own port,
and a berthd restart ([#179](https://github.com/T-Crypt/berth/issues/179)). The gateway serves ComfyUI's
port behind Berth (`--comfyui-listen`), so the web UI, scripts and LAN forwarders wake ComfyUI before it
renders, and a render sent while the card is in a VM waits on disk. `berth notify` shows refused requests,
stuck leases, stowaways and other trouble as Linux desktop notifications. `berth skill install` adds a
ComfyUI skill, so an agent can set up and run image generation through Berth. Background engines run
whenever the card is free ([#172](https://github.com/T-Crypt/berth/issues/172)). A person's switch wins over
the juggle order, and the Steam claim leaves REAPER alone ([#171](https://github.com/T-Crypt/berth/issues/171)).

### Added

- `berth skill install` also writes a `comfyui` skill: how an agent sets up ComfyUI under Berth (the engine
  entry, park, the queue, the gateway's ComfyUI port, models) and generates through it, with the failures it
  will meet and what to do. `berth skill show comfyui` prints it.
- `berth notify` shows berthd's events as desktop notifications, so a refused request, a stuck lease, a stowaway
  or a parked engine loaded behind Berth's back shows up without the harbor open. `[notify] level = "info"` adds
  every switch, drain, park and resume; `[notify] enabled = false` turns it off. `berth service install --notify`
  runs it as a user unit. Linux only for now, through `notify-send`.
- `berth gateway --comfyui-listen ADDR` serves ComfyUI's own port behind Berth: the web UI, API, websocket and
  custom node routes pass through with no key, and a queued workflow (`/prompt` or the web UI's `/api/prompt`)
  first wakes or starts ComfyUI under its lease as a person's switch. A client or a LAN forwarder pointed there
  never sends work to a parked ComfyUI that has no card ([#179](https://github.com/T-Crypt/berth/issues/179)).
- ComfyUI jobs wait for the card on disk: with `on_busy = "queue"`, a `/prompt` sent while the card is in a VM or
  held by a game, a hold or a pinned app is answered at once with a `berth-` job id and submitted once the card is
  free. `/history/<berth id>` reads the result. The queue survives a gateway restart.
- Background engines: `background = true` on an engine makes the gateway run it at `batch` whenever the card has
  been free for `idle_after` (default 60 s), with no lease, waiter, stowaway or running claimed app on it. Any other
  request drains it, and it stays out until the card is free again, so a game or a hold keeps it out. A tagger or an
  indexer in Docker uses `start = ["docker", "start", "-a", NAME]` and `container = NAME`
  ([#172](https://github.com/T-Crypt/berth/issues/172)).

### Fixed

- A parked engine survives a berthd restart. Its run re-attached as active while the run itself still knew it was
  parked, so the next request drained it and the run stopped it. The run now tells the new daemon it is parked, and
  its lease comes back parked: a waiter goes in beside it and a resume wakes it. Its residual counts as its own
  again instead of showing as a squatter.
- A parked engine that a client wakes directly is no longer killed by the next drain
  ([#179](https://github.com/T-Crypt/berth/issues/179)). A ComfyUI `/prompt` sent to :8188 while ComfyUI was parked
  loaded its models back onto the card without telling Berth, so the next request saw an oversized parked residual,
  evicted it, and the unit exited 143 with no reason in its log. berthd now records the load as `lease.unparked`,
  treats the lease as active again, and the next drain parks it again. A parked engine that Berth does stop (ttl,
  RAM floor, pressure) logs `stopping parked ENGINE instead of parking it again: WHY` first.
- A person's switch wins: Launch on the wake page and `/v1/berth/switch` take the card from an equal-priority
  holder whatever the juggle ranking says, and a request no person made (a chat client's background call) does
  not take it back inside the juggle window. Before, Launch of ComfyUI lost to llama-swap whenever
  `[priority] order` ranked llama-swap first, and a later Launch inherited that loss and waited behind an idle
  llama-swap.
- The built-in `steam-game` claim no longer drains engines when the REAPER DAW runs. Steam's launcher and the
  DAW are both named `reaper`, and the rule matched any child of either, such as GTK's sandboxed image loader
  (`bwrap`, `glycin-image-rs`). The rule now also needs the launcher's command line to carry `SteamLaunch`, which
  Steam passes on every game launch. A `[[claim]]` can do the same with the new `parent_cmdline`
  ([#171](https://github.com/T-Crypt/berth/issues/171)).
- A parked engine that holds the whole card (ComfyUI with `keep_comfyui_up`) comes back when asked. Its resume
  waited on its own parked residual ("waiting for comfyui [waiting] to free memory") until something released it.
  A resume released while it waited (the gateway gave up on the wake) could then be granted anyway, as a lease with
  no process behind it. Two leases of one engine no longer count as a juggle ("comfyui keeps the card over
  comfyui").

## [v0.3.5] - 2026-10-22

A box with two NVIDIA cards can pass one card to a VM while the other keeps serving: berthd follows its
card by PCI address (`--gpu 0000:02:00.0`), starts while that card is in the VM, and `berth vfio run` no
longer counts engines on the other card as holders. Multi-GPU stays experimental, one berthd per card.
Hermes Agent joins the agents `berth skill install` covers, with a setup page, and the skill now teaches
any agent to run workflows across engines on one card. On Windows, logon tasks start without a console
window and `berth service status` reads them right, both reported by @azrael-229. Run `berth service
install` again on Windows to switch existing tasks.

### Added

- The Berth skill teaches an agent to run workflows across engines through the gateway: hand a task to
  another model by name, give the card back with `/v1/berth/stop` when that part is done, render with
  ComfyUI and collect the result from `/history`, and run unattended work at `batch`. A gateway test runs
  that loop (an agent's model, strata, ComfyUI, the agent's model again) and checks three clean handoffs.
- `berth skill install --target hermes` installs the Berth skill for Hermes Agent, in
  `$HERMES_HOME/skills/mlops/berth/` (`~/.hermes` when `HERMES_HOME` is unset). `--target all` includes
  Hermes when its home exists, and never creates it. [Hermes Agent](https://github.com/T-Crypt/berth/blob/main/docs/hermes.md) shows Hermes's
  `config.yaml` for the gateway and why its auxiliary tasks should stay on the main model.
- `berth daemon --gpu` and `berth service install --gpu` take an NVIDIA card's PCI address
  (`--gpu 0000:02:00.0`) as well as an index. berthd follows that card from the first reading, and it
  starts while the card is bound to `vfio-pci`: it shows the card as passed through and governs it once
  the card is back. With an index, berthd still refuses to start without its card.

### Fixed

- On Windows, the logon tasks `berth service install` creates start without a console window. Each
  task runs a small wscript launcher in the state directory (`units\<unit>.vbs`), which starts berth
  hidden with its output on the unit's log. Run `berth service install` again to switch existing tasks
  ([#165](https://github.com/T-Crypt/berth/issues/165), reported by @azrael-229).
- On Windows, `berth service status` shows a running task as running. It read the next run time, which
  is N/A for a logon task, instead of the status ([#166](https://github.com/T-Crypt/berth/issues/166),
  reported by @azrael-229).
- A berthd that starts with its card already in a VM names the card by its PCI address in `berth status`
  and in what waiting requests read. Before, both said gpu0, which on a two-card box can be the other card.
- On a box with two NVIDIA cards, `berth vfio run` no longer refuses because an engine on the other card
  is running. The holder check counts the switched card's own `/dev/nvidiaN` and DRM nodes, and counts
  the shared `/dev/nvidiactl` and `/dev/nvidia-uvm` only for a process that holds no other card. An
  engine started without `CUDA_VISIBLE_DEVICES` opens both cards, so it is still named, and the refusal
  says how to pin it.
- On a box with more than one NVIDIA card, berthd keeps governing its own card when another card is passed
  through to a VM. nvidia-smi renumbers the cards that stay, so `--gpu N` now picks the card on the first reading
  only, and from then on berthd follows that card's PCI address. Before, the daemon for the card left on the host
  read a frozen copy of its old index, and the daemon for the card in the VM could read the other card as its own.

## [v0.3.4] - 2026-10-22

The gateway can now switch the card and give it back without a prompt (`/v1/berth/switch`,
`/v1/berth/stop`), read the whole node in one call (`/v1/berth/board`), and fall back to an engine
that needs no card while the primary starts. `berth pair` pairs a phone or browser with the harbor.
Two experimental additions: Linux AMD support, contributed by @jenerestain, and passing the card to
a VM with `berth vfio`. Windows testers' reports fixed the stowaway list, the CPU meter and engine
rates. One upgrade note: the gateway no longer forwards the node's API key to engines (see Security).

### Added

- Gateway: `POST /v1/berth/switch` and `POST /v1/berth/stop` switch the card to an engine or give it back without
  sending a prompt. Stop never touches a pinned holder. The `/gui/` board's Launch now uses the same switch.
- `berth pair` pairs a phone or browser with the harbor: a one-time link and its QR code, a
  **Pair this device** page, and a device cookie for a year. `--list`, `--revoke ID` and `--revoke-all`
  manage devices. berthd keeps only hashes. Pairing is the groundwork for switching engines from the harbor.
- Gateway: `GET /v1/berth/board` reads the node in one call: the card and who holds it, every engine's state and
  actions, and each engine's models with which are loaded.
- Linux AMD support (experimental), contributed by @jenerestain. `berth daemon --gpu-backend amd`
  governs a discrete RDNA3 or RDNA4 card, or a Phoenix APU (Radeon 780M), read from sysfs and DRM
  `fdinfo` with no ROCm. `--gpu N` names DRM cardN. On an APU, reserved VRAM and GTT (shared host
  RAM) are tracked apart, only whole-card leases are granted, and parking is refused. `auto` keeps
  NVIDIA whenever `nvidia-smi` is installed, so existing NVIDIA setups are unchanged.
- Card passed through to a VM (experimental). While the governed card is bound to `vfio-pci`,
  `berth status` and its JSON show it as passed through to a VM, and waiters are told why nothing is
  granted. While a VFIO hold is granted, berthd does not open the card, so a driver switch can run.
  `card.passthrough` and `card.returned` events mark each change.
- The harbor shows a card passed through to a VM (experimental): a GPU IN VM tag on every tab, the
  card's panel and the departures board marked, the change named in the log, and the session left as a
  gap in the tide.
- `berth vfio status` and `berth vfio run` (experimental, Linux only) for passing the governed card to
  a VM. `status` shows IOMMU, the card's IOMMU group with each function's driver, and the processes
  holding the card. `run -- CMD` drains the card, stops berthd's own probe for the hold, refuses while
  any process holds it, runs your own switch script with `BERTH_VFIO_DEVICES` set, and releases the
  hold only when the card is back on its host driver. `--before` and `--after` run your own commands
  around the session, for example to stop a service that holds the card and start it again once the
  card is back. Berth never switches drivers or asks for passwords. See docs/vfio.md; `contrib/vfio`
  has an example launcher and the libvirt device entries.
- Gateway fallback routing: an `[[engine]]` may name a `fallback`, another engine in the file that
  needs no card (a CPU llama-server, an Ollama on another box), and `fallback_after` (10 s by
  default). A request that has waited that long for its own engine is proxied to the fallback when
  the fallback answers its probe at that moment, with the body's model renamed when `fallback_model`
  is set. A non-streaming answer carries `X-Berth-Fallback: <fallback>`; a streaming one, whose SSE
  preamble was already sent, gets the fallback's stream after one `: berth: fallback <fallback>`
  comment. The gateway never starts, leases or drains the fallback, and the primary's start is never
  cancelled, so later requests land on it. The fallback never receives the node's API key, only its
  own key from its entry when it has one. One hop: `berth config check` refuses chains.
- Cgroup attribution closes the one known stowaway window (chaos scenario 3: a child
  whose parent exits within one 2 s tick). On Linux with a systemd user manager,
  `berth run` execs the engine in its own transient cgroup scope (`systemd-run --user
  --scope`, unit `berth-run-<name>-<rand>`), which every child inherits on fork: a
  child that escapes its process group and reparents stays the lease's, the lease
  turns stuck naming it, `berth reclaim` lists it, and a whole-card request is never
  granted `contested` over it. A GPU process in a scope no live lease recorded is a
  stowaway as before, and a process outside every scope is never attributed to a
  scopeless lease. Without a user manager, inside a `Type=notify` service (where
  systemd only accepts readiness from the service's own cgroup), and on Windows, the run
  starts as before and the window stands.
- `kv_snapshots` and `kv_snapshots_mib` on an `[[engine]]` entry: the drain saves an idle slot's
  prompt cache into the engine's `--slot-save-path` directory once the boundary is reached, keeps
  the directory within its budget (16 GiB by default, above the library free floor), and the
  gateway restores the newest snapshot of the engine's model into its empty slots before the first
  request, so a sequence of agents skips the prefill after each switch. The snapshots are keyed by
  the model the engine itself names on `/v1/models`, so an engine that lists none or many
  (llama-swap) never snapshots, and nothing crosses models. The restore also warms the files into
  the page cache during the start's wait: cached, never reserved. A save is bounded at 60 s and a
  restore at 30 s, so whatever goes wrong along the way costs one line and the switch goes on as
  before. A snapshot holds the conversation's tokens: the ledger is owner-only, and the README asks
  for a private directory.
- `park_ttl` on an `[[engine]]` entry sets how long that engine stays parked before Berth stops it,
  in place of `[park] ttl`. With `keep_comfyui_up = true` and a short `park_ttl`, a ComfyUI node that
  calls another engine (a chat panel calling llama-swap) gets its answer. The drain leaves ComfyUI
  up, and Berth stops the server once the ttl passes
  ([#121](https://github.com/T-Crypt/berth/issues/121)).

### Changed

- The `chat` shelf is now called `text`: the shelf names the kind of engine that loads a model, and
  embedders, rerankers and vision or OCR models sit there too. `berth models`, its JSON and the
  harbor say `text`. `shelf = "chat"` in berth.toml, `--shelf chat` and catalogs from older
  machines still read as `text`. Asked by @azrael-229
  ([#148](https://github.com/T-Crypt/berth/issues/148)).
- The README keeps the overview, quick start and screenshots, and the reference moved to pages under
  `docs/`: install, engines, leasing, models, gateway, the harbor, interfaces, benchmarks, roadmap and
  FAQ. The README's old Tested hardware, Swap numbers and Roadmap headings link to their new pages.

### Security

- The gateway no longer forwards the node's API key to engines. A proxied request, fallback and
  ComfyUI routes included, carries the engine's own key when its entry has one (`api_key_env` or
  `api_key_file`) and no `Authorization` when it has none. If an engine of yours checked the node's
  key, give it its own key in its `berth.toml` entry.

### Fixed

- Windows: the host's CPU is read (GetSystemTimes), so the harbor's machine meter and `berth status` show real CPU
  use instead of 0%. Windows has no load averages: the node now leaves them out of its JSON and the harbor and
  `berth status` say n/a instead of three zeros. Reported by @azrael-229 (#139).
- One empty `models--*` husk no longer makes a whole store read as an HF cache with no models,
  reported by @azrael-229 (#138). A root is an HF cache only when a `models--*` directory holds
  `snapshots`, so an abandoned download beside plain models keeps them listed.
- The gateway's `/gui/` board launches an engine that has a `start` command but no `gui` URL (Strata, a
  llama-server). Its Launch button answered 404 and stayed on "Launching..."; it now starts the engine under a
  lease and shows Running once it answers. A refused start shows its reason instead of hanging.
- `berth vfio status ADDR` asks berthd for its view instead of calling it unreachable, and while the
  card is in a VM it says so instead of printing the last memory reading as current.
- The wake page and start errors show an engine's last log line without terminal color codes
  (`[32m[INFO][0m`), and a progress bar's line as its last redraw.
- Windows: a process the GPU counters report but nvidia-smi does not list, such as dwm.exe
  holding the card's memory, now shows its name instead of a blank one.
- The harbor engine cards and `berth status` draw an unreported rate as unknown, not zero. An
  engine whose counters endpoint never answered (a llama-swap whose llama-server starts without
  `--metrics`) shows n/a for decode, prefill and the token totals, and the ENGINE table prints a
  dash. Reported by @azrael-229 ([#140](https://github.com/T-Crypt/berth/issues/140)).
- Windows: desktop apps no longer fill the stowaway list. nvidia-smi lists every graphics client with
  no memory figure, so explorer, Chrome, OneDrive and 30 more showed as 0.0 GiB stowaways. A listed
  process now needs the same 64 MiB in the GPU counters as an unlisted one. dwm.exe, whose counter
  reports a committed reservation of 11 to 14 GiB, counts as the desktop baseline, as Xorg does on
  Linux, so DOCKED and STOWAWAY no longer add up past the card. Reported by @azrael-229
  ([#149](https://github.com/T-Crypt/berth/issues/149)).
- An engine card no longer reads 0.0 t/s for most of a llama.cpp generation. llama.cpp adds a
  request's tokens to its counters only when the request ends, so the decode and prefill rates
  sat at 0 and spiked once per request. While a request runs, the card now shows the rate the
  last finished request measured; an idle engine still reads 0. Reported by @azrael-229
  ([#147](https://github.com/T-Crypt/berth/issues/147)).

## [v0.3.3] - 2026-10-21

Fixes from the Windows testers and two gateway additions. On a single-GPU Windows desktop, the
squatter total no longer passes the card's used memory, so `berth run` gets its grant while a model
is loaded. A lease whose `berth run` process dies after attach now frees itself, and the Windows check
kit prints its per-process rows and events again. The gateway reads the next engine's files into the
page cache while the holder drains, and it measures every start it runs and prices a switch, or a
chain of them, from those times.

### Added

- Measured switch costs on the gateway: it times every start it runs, from the lease
  grant to the engine answering, and keeps the last 20 times per engine and tier in
  `~/.local/state/berth/swapcost.json`. `GET /v1/berth/cost?engine=NAME` answers one
  estimate per tier from those times (an estimate with `known:false` has no samples
  behind it), and `POST /v1/berth/plan` prices a declared chain: the per-step estimate, a
  lower-bound total with its unmeasured count, the engine to prefetch at each step, and
  the engines the chain comes back to. A failed start records nothing, and every route
  takes the node's key like the rest of the gateway.
- `prefetch` on an `[[engine]]` entry: absolute file and directory paths the gateway asks the
  kernel to read into the page cache the moment it decides to start that engine, so the disk
  reads overlap the drain of the engine it replaces (when the machine has the RAM to keep them). A directory means its own files,
  not its subdirectories. The ask commits no RAM, since the kernel takes the pages back when the
  machine needs them, and it never delays or fails a start: a file that cannot be asked for is
  one WARN line. A relative path fails `berth config check`, and `berth prefetch MODEL` makes the
  same ask by hand.

### Fixed

- The Windows check kit (`contrib/windows/check.ps1`): the per-process rows render again, the label and
  the MiB figure computed before the row list, and the status reads the keys it actually has
  (`squatters`, `unprotected`, `leases`; there is no `holders`). `berth events` is called with
  `--format json`, and a berth that answers nothing leaves its stderr in the report instead of
  a silent "returned nothing".
- The squatter sum is bounded by the memory the driver reports the card as
  using: on Windows a process's reading counts its committed reservation, so
  while the v0.3.2 per-process cap bounds one process, the sum could still
  exceed the card's real usage (the desktop compositor read as 11 GB on a
  16 GB card the driver reported at 15.5 GB in use) and a `berth run` request
  that fit the free space the driver actually shows was refused forever.
  Admission, the contested-grant figure and the "squatters hold N MiB" wait
  reason now count the bounded total, and the per-squatter status and event
  entries keep the raw readings. While it clamps, the bound logs at most one
  INFO line per change of that state, never per tick.
  [#103](https://github.com/T-Crypt/berth/issues/103)
- A lease whose attached run process dies without the wrapper's disconnect
  reaching the daemon (the run's tree force-killed, a crash, a power loss)
  is no longer left granted with an empty PIDS list: the broker now checks
  the attached process itself on every tick, and after it has been seen
  gone on two consecutive ticks it releases the lease exactly as a
  disconnect would, once the card shows nothing of the run left. A PID the
  kernel reused counts as gone, a lease that names a container or still
  counts a process on the card is left alone, and nothing is signalled.
  The event log gets `lease.orphaned`, then `lease.released` and
  `lease.freed` ([#104](https://github.com/T-Crypt/berth/issues/104)).

## [v0.3.2] - 2026-10-20

Fixes from the first Windows testers, and four contributions. On Windows, the Epic Games
launcher no longer holds the card from the tray, per-process VRAM counts only the governed card,
and `berth service install` starts its tasks and writes their logs. Engines get a minimum turn,
drain and park requests carry the engine's key, the key can live in an owner-only file,
`--fail-closed` now covers drain boundaries, and a ComfyUI session can hand the card back when
its work is done. The harbor gets a Home Screen icon.

### Added

- `min_turn` on an `[[engine]]` entry and `berth run --min-turn`: a minimum turn. For that
  long after the grant the engine keeps the card: a request of equal, lower or higher
  priority cannot drain it, only a hold can. A blocked waiter is told how much of the turn is
  left, and `berth status` shows it in the TURN column. When the turn ends the normal rules
  apply; a re-attach after a daemon restart starts a fresh turn.
- `[harbor] listen` and `[gateway] listen` in berth.toml, read by `berth harbor` and
  `berth gateway` when their `--listen` flags are not given, and validated by
  `berth config check`: the gateway key is loopback only, the harbor key takes any
  host:port, a LAN address being the explicit opt-in it already is. `berth service install`
  no longer writes a hardcoded `--listen` into the units and tasks, so a port change needs
  a restart, not a reinstall (#89).
- On Windows, `berth service install` starts each task it creates with `schtasks /Run` and
  reports it, keeps a task it replaces whose XML differs as a .bak in the state directory
  like the systemd path keeps a differing unit, and each task appends its output to
  `<state>\logs\berthd.log` and its siblings, which `berth service status` prints (#89).
- `api_key_file` on an `[[engine]]` entry and `berth run --api-key-file`: the engine's key in
  an absolute file only its owner can read, as an alternative to `api_key_env`. Symlinks and
  FIFOs are refused, the two sources are exclusive, and on Windows the file form is refused
  with a message. [#85](https://github.com/T-Crypt/berth/pull/85)
- `--fail-closed` covers drain boundaries too: when a slot list or a ComfyUI queue cannot be
  read, or `drain_max` passes, the drain keeps the engine and its lease instead of stopping it,
  and the next drain tries again. Without the flag nothing changes.
  [#86](https://github.com/T-Crypt/berth/pull/86)
- `exit_comfyui_idle` and `exit_comfyui_idle_after` (and their `berth run` flags): a ComfyUI
  run hands the card back once the session's new work is done, or after an interval with no
  job. Off by default. [#87](https://github.com/T-Crypt/berth/pull/87)
- The harbor's iOS Home Screen icon: Pilot, the harbor master llama, with `berth` as its
  title. [#93](https://github.com/T-Crypt/berth/pull/93)

### Fixed

- Drain, park, resume and readiness requests carry the engine's `api_key_env` key, so an
  engine that requires it no longer refuses the slot check and unload of its own drain.
  [#84](https://github.com/T-Crypt/berth/pull/84)
- The built-in `epic-game` claim no longer holds the card while only Epic's background services
  run. Its exclusion named `EpicOnlineServices`, but the folder on disk is `Epic Online Services`,
  so the overlay and helper processes matched as a running game and every engine waited behind
  them. [#81](https://github.com/T-Crypt/berth/issues/81)
- On Windows, per-process VRAM now counts only the card Berth governs and cannot exceed it
  ([#82](https://github.com/T-Crypt/berth/issues/82)). The `Dedicated Usage` counter PDH reads reports a process's committed reservation,
  which a driver can report many times above the card's real memory, and on a multi-GPU
  machine it mixes every adapter together, so one process could read as holding more VRAM than
  the card holds while the other card's memory landed on the governed one. Berth now keeps
  only the instances on the governed card's adapter, found by matching its `pci.bus_id`
  against the adapters D3DKMT lists, and caps each process's figure at the card's total. A
  capped reading is logged at most once per process per minute, and if the card's adapter
  cannot be pinned to one LUID Berth counts every adapter and says so once.

## [v0.3.1] - 2026-10-20

### Fixed

- `berth update` and `berth update --check` always ask GitHub; before, a "no newer release" the
  harbor had kept for up to a day could answer them right after a release.
- A pre-release or pseudo-version build (`0.3.0-rc`, `0.2.1-0.2026...`) now sees its release as
  newer; a pre-release is still never offered as an update.

## [v0.3.0] - 2026-10-20

Fast swap and proof. Engines that can offload themselves park in RAM on a drain and come back
without a reload from disk, under the same lease rules: Berth admits a park only when measured RAM
covers it and evicts parked engines first when memory runs short. Leases free only after a card
read that came after the release, a gateway restart keeps the engines it started, and streaming
requests stay alive while an engine loads. `berth reclaim`, `berth stop` and `berth resume` give
the operator a way out of every lease state. Engines in Docker or Podman belong to their lease.
The failure scenarios in `contrib/chaos` run on any card, and Windows runs the full test suite in
CI.

Known gaps, for v0.3.x: a child that escapes its wrapper and whose parent exits within one 2 s
tick still shows as a report-only stowaway (cgroup attribution will close it); `cuda-checkpoint`
parking is not measured yet; the vLLM and SGLang park adapters are experimental until measured;
KV snapshots, swap-cost estimates on the live daemon, gateway fallback routing and JIT models for
a standalone llama-server have their building blocks merged and are wired in v0.3.x.

### Added

- The Berth park protocol: three endpoints an engine can serve on its own
  HTTP API to be parkable without a Berth-side adapter, `POST /berth/park`,
  `POST /berth/resume` (both without a body) and `GET /berth/state`, which
  answers one of `hot`, `parking`, `parked`, `resuming`. Berth detects it
  with a single state read of 3 s or less, parks an engine through it, and
  waits for a card read to show the residual before the next engine takes
  the card; a park that leaves the card full falls back to the normal
  drain. The contract, timing, idempotency rules and a minimal reference
  server are in contrib/PARK-PROTOCOL.md, written for engine authors.
- `park = "hook"` with no `park_url`/`resume_url` on an engine type
  outside the built-in adapter table is now valid: on a drain Berth asks
  the engine's `GET /berth/state`, and if it answers the Berth park
  protocol the engine parks through it, otherwise it drains as today. A
  config warning names the fall-back, and one URL without the other
  stays an error.

- `berth update [--check] [--yes] [--force]`: asks the release page whether a newer
  berth exists, and without `--check` downloads this machine's binary and the
  release's SHA256SUMS, checks the hash, and replaces the running binary in place
  after confirmation, then names what to restart without restarting anything. The
  check is one GET to api.github.com's releases/latest, at most once every 24 h
  (the answer is cached in the state directory, the User-Agent is the running
  version and nothing else); the `[update] check` config key, on by default, is
  Berth's own contact with GitHub, off by that one line. A dev build is refused
  unless `--force`, and a checksum mismatch refuses the download.
- The harbor's header shows a newer release while the update check is on:
  `GET /v1/update` serves the cached answer (one GET to the GitHub API at
  most a day, retried within the hour when it fails), and the notice carries
  the release, a link to it, and a button that copies `berth update`. The
  page makes no request of its own beyond reading that one endpoint, and
  with `[update] check = false` the harbor never touches GitHub and shows
  nothing.
- The harbor's LIBRARY panel: every model in the configured roots with its
  shelf, quant, size, CACHED share (COOL or COLD), the engine serving it when
  one reports it resident, and that engine's estimated VRAM. The data comes
  from the new `GET /v1/models` on the harbor, which computes what `berth
  models --format json` prints and walks the roots at most once per 30 s.
  Each row carries the `berth prefetch NAME` and `berth models show NAME`
  commands as copy buttons; the harbor stays read-only.
- The harbor's lease views show the v0.3 parking states: a WARM badge on a
  parked engine, with the RAM its weights hold (the engine's learned
  footprint) and the age; PARKING as the transitional state on the
  departures board and in the log. Boarding rows carry a Q flag with the
  queue position and the node's completion estimate when the status payload
  names them. A lease's ticket names the tier the weights live in (HOT on
  the card or WARM in RAM), the queue rows, the container a run is in, and
  the exact terminal order for it (`berth stop ENGINE`, `berth resume
  ENGINE`, `berth reclaim LEASE`) beside copy buttons.
- The harbor's engine cards show each engine's learned footprint as
  `est. VRAM`, beside the engine's own reports.

- `berth service install [--gateway] [--harbor] [--dry-run]`, `berth
  service uninstall` and `berth service status`: run the node, and the
  gateway and the harbor when asked, as user services. On Linux they are
  systemd user units rendered from the files in contrib/ (the binary the
  user runs in place of the one those files name) under
  ~/.config/systemd/user/, started with `systemctl --user enable --now`;
  on Windows they are Task Scheduler logon tasks under \Berth, created
  with schtasks, no admin needed, running in the user's session where
  their GPU apps are, hidden, without a time limit, and restarted on
  failure (three tries a minute apart). A unit file that differs is kept
  as .bak, `--dry-run` prints what would be written and run and changes
  nothing, and status says for each of the three whether it is installed
  and running. On Windows the services run; the driver's per-process VRAM
  reading is the next gap, W-1 in docs/WINDOWS-2026-10-20.md.
- `contrib/windows/check.ps1`: the operator's checklist for a Windows
  node on a real NVIDIA box. It writes one report file, ready for the
  drain-report issue form: the berth version and the node's services,
  nvidia-smi, the card and its processes with berth's reading next to the
  driver's (the same counter Task Manager reads, plus the processes the
  driver sees that berth does not), one run of a CUDA app of your choice
  under `berth run`, and the event log around the run. Plain Windows
  PowerShell 5.1, no modules.
- A place in the queue and an estimate in every wait reason: every reason
  the broker sends a waiter starts with its place ("next in line", "2nd in
  line (behind interactive comfyui)"), and the status waiting table shows
  the place and a start estimate for each waiting lease. The estimate
  prices only what a book of measured switch times has measured, one start
  per waiter ahead plus its own; an unmeasured start says unmeasured and
  adds no number, and the holder's drain is never in it, because a request
  runs as long as it runs. The broker takes the book on its config
  (SwapCost); with none, the reasons carry the place only.

- The prediction of switch times: `internal/swapcost` records the times
  completed switches took, per engine and tier (hot on the card, warm
  parked in RAM, cool in the kernel page cache, cold on disk), keeping
  the last 20, and answers the next switch as the median of what it has
  seen. A tier with no samples stays unknown and is never filled with a
  guess, so a plan total with unmeasured steps is a lower bound, "at
  least N s, M steps unmeasured", not a promise. `Plan` works out a
  chain an orchestrator declares ahead of time, step by step: the cost
  of each switch, the engines to prefetch while the current holder
  drains, and the engines the chain comes back to, so the caller parks
  them in RAM instead of stopping them. Groundwork; wired to the daemon
  and the gateway in a later PR.
- The building blocks for KV snapshots: `internal/kvsnap` saves a
  llama.cpp engine's busy slots to files on disk and restores them
  before the next engine's first request, so a sequential run of
  sub-agents does not prefill its context again after every model
  switch. The slot client reads the engine's /slots list and drives the
  engine's --slot-save-path actions; the index keeps the snapshot
  directory in a ledger (a hash-named file per model and slot, never
  across models), within a byte budget and above the library's storage
  floor, and warms a model's snapshots into the kernel page cache, the
  RAM tier, which is cached, never reserved. Groundwork; wired into the
  drain and start paths in a later PR.
- Windows sees what the card holds: per-process VRAM comes from the GPU
  Process Memory counter (the PDH counter Task Manager reads), which
  fills in an engine's own figure where the driver says [N/A] and lists
  a graphics process or game holding more than 64 MiB of dedicated VRAM,
  so squatters and claims count it. Host RAM and the page file come
  from GlobalMemoryStatusEx, so the gateway headroom guard and park
  admission work on Windows, and root space comes from GetDiskFreeSpaceEx,
  so roots, floors and `berth storage` work on an NTFS drive.
- The test suite runs on windows-latest in CI, alongside the Linux job
  and the existing Windows cross-build check. Tests that shell out to
  sh, sleep or true, or depend on the Unix signal ladder, run where
  those exist and are marked `//go:build unix`.

- The page-cache warmth of a model library: `berth models` gains a CACHED
  column (the share of a model's files the kernel page cache still holds,
  summed over its parts and its companions, with the tier that share reads
  as: COOL at half or more, COLD below), `berth models show` says what of
  one model sits in the page cache, and the JSON carries `cached_bytes`.
  The check reads the kernel's page table (mincore) in 1 GiB slices and
  never a byte of a file, so it cannot pull a page in; `--no-cache-check`
  skips it. The page cache is the kernel's and can vanish when the machine
  needs the RAM, so the column says a restart is likely to read from
  memory, never that any RAM is held.
- `berth prefetch MODEL_OR_PATH`: ask the kernel to read a model's files
  into the page cache (posix_fadvise WILLNEED). The command returns as
  soon as the ask is made; the kernel does the reading in the background
  and commits no RAM of its own. This is the manual form of what the
  gateway will do for the next engine while the holder drains.
- The `internal/pagecache` package behind both: `Resident` (a file's
  resident share, measured read-only) and `Prefetch`. Off Linux both
  report an unsupported interface, which the listing shows as unknown
  rather than a failure.
- `berth reclaim [LEASE] [--yes]`: lists the processes a stuck lease recorded
  and, only with `--yes`, stops exactly those (SIGTERM, then SIGKILL after
  `--grace`), re-checking PID and start time before every signal. Processes
  no lease recorded are listed as report only.
  [#48](https://github.com/T-Crypt/berth/pull/48)
- Every descendant of an engine's wrapper is recorded each tick (PID plus
  start time), so a child that escapes its group and reparents keeps the
  lease stuck under its own name instead of showing as a stowaway.
  [#48](https://github.com/T-Crypt/berth/pull/48)
- `contrib/chaos`: `hog.py` and the failure scenarios anyone can run, a drain
  report issue form, and a tested-hardware table in the README.
  [#44](https://github.com/T-Crypt/berth/pull/44)
- `contrib/bench/swap`: times model switches through the gateway (cold and
  warm, per engine), with VRAM after drain, RAM, identical-output and leak
  checks. [#47](https://github.com/T-Crypt/berth/pull/47)
- The engines' VRAM footprints: a freed lease folds its measured peak into
  its engine's record (the most memory seen, the last run's peak, the run
  count), kept in `~/.local/state/berth/footprint.json` across restarts.
  `berth status` shows the last run's peak as EST. VRAM beside the
  engine's own figures, and the JSON names it `estimated_vram_bytes`; it
  is an estimate, never a reservation. A run that holds far more than the
  learned figure (1.5x, after three runs) logs an `engine.footprint`
  event.
- `drain_max` (berth.toml) and `berth run --drain-max DURATION`: a ceiling
  on how long a drain waits at a boundary (a busy slot, a running ComfyUI
  job) before it runs the normal stop ladder; 0 = unbounded, the default.
  While a boundary is busy the wrapper prints a line each minute naming
  the slots and the wait age, and the ceiling says so when it ends the
  wait.
- `berth stop ENGINE [--wait]`: stop an engine Berth started, on purpose.
  The daemon asks each active or draining lease of the engine (by name or
  engine family) to give the card back through the normal stop ladder, and
  a lease frees only after a card read shows the engine's memory gone. A
  pinned lease is asked too: the pin keeps the scheduler off it, not an
  explicit stop. An engine Berth never leased is refused by name, and a
  stuck lease is left to `berth reclaim`. `--wait` follows the event log
  until the leases are freed (exit 0) or stuck (exit 2, naming them).
  Stopping the gateway no longer stops its engines: they run outside its
  cgroup, and `berth stop ENGINE` is how one of them is stopped on purpose.
- Park in RAM, the broker side: a draining lease whose engine can offload
  itself asks to park; admission runs over the machine's readings, the
  parked lease keeps its residual counted on the card, and a waiter builds
  beside a small residual or evicts a big one (past the ttl, under the RAM
  floor, or a step at a time under memory pressure). Parked RAM is a
  reading, never a reservation.
- The built-in park adapters: ComfyUI (its unload keeps the models in RAM
  until pressure), vLLM (`/sleep?level=1`, `/wake_up`; the server starts
  with `--enable-sleep-mode` and `VLLM_SERVER_DEV_MODE=1`), and SGLang
  (`/release_memory_occupation`, `/resume_memory_occupation`; the server
  starts with `--enable-memory-saver --enable-weights-cpu-backup`). Berth's
  own park protocol (the same three-call shape any engine can serve) is
  documented in `contrib/PARK-PROTOCOL.md` and auto-detected:
  `park = "hook"` with no hook URLs probes `GET /berth/state` once.
- `berth resume ENGINE`, and the gateway's requests to a parked engine,
  resume the lease at its own priority and never proxy to an engine whose
  wake has not finished.

### Changed

- One ComfyUI client, one atomic file write that fsyncs the file and its
  directory, and one `/slots` rule, shared across the daemon.
  [#45](https://github.com/T-Crypt/berth/pull/45)
- Releases publish their CHANGELOG section as the release notes.
  [#44](https://github.com/T-Crypt/berth/pull/44)

### Fixed

- A released lease frees only on a tick whose card read came after the
  release and shows none of its processes, never inside the release itself.
  [#48](https://github.com/T-Crypt/berth/pull/48)

## [v0.2.0] - 2026-10-19

### Added

- Holds and claims: games and other apps get the card while they run, and
  Steam, Lutris and gamescope are covered out of the box.
  [#22](https://github.com/T-Crypt/berth/pull/22)
- The Windows node, experimental: process attribution, claims and
  job-object drains work today. [#23](https://github.com/T-Crypt/berth/pull/23)
- `berth skill install`: an agent skill that teaches coding agents to ask
  Berth for the card instead of killing GPU processes.
  [#24](https://github.com/T-Crypt/berth/pull/24)
- A reader for voice engines, starting with Kokoro-FastAPI.
  [#25](https://github.com/T-Crypt/berth/pull/25)
- `berth pull hf:ORG/REPO` and `berth verify`: Hugging Face downloads with
  a resume, checked byte for byte against the size and sha256 the Hub
  publishes. [#26](https://github.com/T-Crypt/berth/pull/26)
- `berth models`: the model library on disk, GGUF headers, and the
  `berth models export ollama` conversion.
  [#28](https://github.com/T-Crypt/berth/pull/28)
- The gateway's wake page: a bookmark to a stopped engine's web UI that
  shows who holds the card and starts it, plus `drain_slots` so servers
  with `/slots` hand off at their request boundary.
  [#30](https://github.com/T-Crypt/berth/pull/30)
- Shelves for models (chat, image, audio), `berth storage` with each root's
  filesystem and free-space floor, and `berth pull civitai:VERSION_ID` with
  the site's own hashes. [#33](https://github.com/T-Crypt/berth/pull/33)
- The ComfyUI suite commands: `berth engine install`, `update`, `show`,
  `rollback` and `remove`, with the git-pinned components and the trailing
  model-roots rewrite. [#34](https://github.com/T-Crypt/berth/pull/34)
- The gateway's gui plane index, every engine with its state and its launch
  button. [#35](https://github.com/T-Crypt/berth/pull/35)

### Changed

- The README leads with what Berth does and documents the model library.
  [#27](https://github.com/T-Crypt/berth/pull/27)
- Fresh visuals: an animated banner, a how-it-works diagram and a shorter
  first screen. [#31](https://github.com/T-Crypt/berth/pull/31)
- The harbor interface polish: one head rhythm, one KPI grid on every
  screen, touch-sized phone layout and a documents-first nav.
  [#32](https://github.com/T-Crypt/berth/pull/32)

### Fixed

- `berth run` reads an engine's settings from berth.toml, and a flag set by
  hand still wins. [#36](https://github.com/T-Crypt/berth/pull/36)

## [v0.1.0] - 2026-10-11

Berth v0.1.0: the VRAM leasing service for every GPU you run. Leases with
priorities, the measured release (a grant only after the driver shows the
memory free), stuck and contested detection, unprotected runs, the event
log, the harbor web UI and the first engine readers.

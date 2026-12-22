<p align="center"><img src="assets/banner.svg" alt="Berth banner: a harbor master on a night pier hands a padlock lantern to a dock board of GPUs." width="100%"></p>

<p align="center">
  <a href="https://github.com/T-Crypt/berth/releases"><img src="https://img.shields.io/github/v/release/T-Crypt/berth?color=7ad4f2&amp;labelColor=0a1017" alt="latest release"></a>
  <a href="https://github.com/T-Crypt/berth/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/T-Crypt/berth/ci.yml?branch=main&amp;label=ci&amp;labelColor=0a1017" alt="CI status"></a>
  <img src="https://img.shields.io/badge/go-1.27-7ad4f2?labelColor=0a1017" alt="Go 1.27">
  <img src="https://img.shields.io/badge/runs%20on-linux%20%7C%20windows%20(experimental)-e8b56f?labelColor=0a1017" alt="Linux, Windows experimental">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-7ee8ac?labelColor=0a1017" alt="Apache-2.0"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> &nbsp;·&nbsp; <a href="#how-it-works">How it works</a> &nbsp;·&nbsp; <a href="#berth-and-llama-swap">llama-swap</a> &nbsp;·&nbsp; <a href="#what-berth-does">What it does</a> &nbsp;·&nbsp; <a href="#platforms">Platforms</a> &nbsp;·&nbsp; <a href="#documentation">Docs</a>
</p>

# Berth

Berth makes your GPU programs take turns. A model server, a ComfyUI workflow, a game and a
render each takes a lease, which is permission to use the card. Berth grants the next lease only
after the GPU driver reports the memory free.

One Go binary. No cloud account. Nothing else to install.

> **Status: beta.** Berth runs daily on an RTX 4090 beside llama-swap, NInfer, Strata, ComfyUI
> and games. Linux with NVIDIA is the supported path; AMD, Windows, multi-GPU and VFIO stay
> experimental. The [platforms](#platforms) table lists what is tested, and the
> [roadmap](docs/roadmap.md) lists what is next and what Berth will not do.

Berth governs one machine, not a fleet: one to eight GPUs in a workstation or small server. It is
not a cluster scheduler, a cloud service or an account system.

## Why Berth

Many GPU programs take the card when they start. That fails when:

- two programs load together and one runs out of memory;
- a game or a render starts and leaves no memory for the model;
- a crashed process keeps its memory and the next model will not load.

Berth puts those programs in one queue and grants the card only when the GPU driver reports the
memory free.

## Quick start

```sh
go install github.com/T-Crypt/berth/cmd/berth@latest
berth service install --harbor
berth status
berth run --as llama --priority foreground -- llama-server -m model.gguf --port 8080
```

- Open the harbor at <http://127.0.0.1:9798/>.
- `berth status` shows the card, leases, waiters and estimated VRAM.
- Release binaries, Linux packages, the container image, Windows tasks, manual setup and uninstall: [Install](docs/install.md).
- Engine recipes: [contrib/INTEGRATION.md](https://github.com/T-Crypt/berth/blob/main/contrib/INTEGRATION.md).

## How it works

<p align="center"><img src="assets/how-it-works.svg" alt="How Berth works: clients ask for the card, berthd queues them by priority, drains the holder, waits for the GPU driver to report free memory, then grants the lease." width="100%"></p>

1. A program asks for the card through `berth run`, the gateway, ComfyUI's API or a claim.
2. berthd, the daemon, queues the request by priority: `hold`, `foreground`, `interactive`, `batch`.
3. The holder finishes its reply or job. Berth drains it, meaning it stops the holder at a safe point, and waits until the GPU driver reports the memory free.
4. Berth grants the lease and starts the next program. The request that waited gets its answer.

A process that holds VRAM without a lease is a stowaway. Berth reports its PID and memory and
leaves it running.

## Berth and llama-swap

Use both. llama-swap swaps the models it starts from its own config. Berth governs the whole
card, and llama-swap runs under it.

- `berth wire llama-swap --config PATH --write` adds a lease to every model in one pass. `--update` keeps flags you added by hand.
- Berth puts ComfyUI, Ollama, vLLM, games and desktop apps in the same queue.
- Berth grants only after the GPU driver shows the memory free.
- Berth reports a process that holds VRAM without a lease and leaves it running.

## What Berth does

### Shares one card

- Engines take turns. Start each one with `berth run`, or let the gateway start it.
- Priorities decide the queue: `hold`, `foreground`, `interactive`, `batch`.
- A waiter sees the reason for the wait and its place in line, not an out-of-memory crash.
- ComfyUI finishes the current image job before the handoff.
- `min_turn = "5m"` keeps an engine on the card for five minutes after a grant. Only a hold takes it sooner.
- Containers work: `--container NAME` for Docker or Podman, `--compose PATH` for a Compose project.
- `learn_size = true` sizes a lease from what the engine has held, so engines that fit share the card.
- Restart berthd and running engines stay up and re-attach with their leases.

### Finds your engines

- Berth reads llama.cpp, llama-swap, Ollama, vLLM, SGLang, ComfyUI, Kokoro, LM Studio, KoboldCpp, TabbyAPI and LocalAI on their default ports.
- Add any OpenAI-compatible or custom server by URL or port.

### Games, apps and holds

- Games take the card while you play. Berth drains AI engines until you quit.
- Berth detects Steam, Lutris and gamescope games on Linux, and Steam, Epic, GOG, EA, Ubisoft, Xbox and Battle.net games on Windows.
- Berth counts the VRAM Blender, DaVinci Resolve, OBS, Kdenlive, Premiere and After Effects use, without a stowaway report.
- `[[claim]]` in `berth.toml` covers anything else, by name, command line, launcher or container (a Proxmox LXC as `lxc:101`).
- `berth hold` frees the card for a call or a game. Ctrl-C gives it back.
- `berth train` locks one or more cards for a training run. berthd refuses other requests until it exits.
- `berth run --pinned` keeps an app on the card and lets it share.

### Gateway (preview)

- `berth gateway` puts every engine behind one OpenAI-compatible port. Name a model and Berth starts its engine, waits for the load and streams the answer.
- ComfyUI's workflow API goes through the same lease.
- OpenAI, Anthropic and Responses clients work unchanged.
- The routes are `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/messages`, `/v1/messages/count_tokens` and `/v1/responses`.
- Wake pages (`--gui-listen`) show who holds the card when you open a stopped engine's UI, with a Launch button.
- Berth requires the node key on every API route. The gateway listens on loopback by default and refuses browser origins.

### Faster switches

- Engines park in RAM. ComfyUI, vLLM, SGLang and engines that serve the [park protocol](contrib/PARK-PROTOCOL.md) move weights to system memory on a drain and resume from there.
- `cuda-checkpoint` parks engines with no park hook, such as llama.cpp and NInfer. A 23.1 GB NInfer returns in 3.3 s where a reload takes 14 s.
- `whole_machine = true` stops the drained engine and evicts parked engines before the grant, for engines such as Strata.
- Engines can lend part of the card (experimental). An engine that shrinks its cache gives memory to a sized waiter and keeps serving. [Details](docs/gateway.md#lending-part-of-a-card).
- `berth stop ENGINE` drains an engine on purpose, `berth resume ENGINE` puts a parked one back, and `berth reclaim` stops what a stuck release left behind, after you confirm.

### Models

- `berth pull hf:org/repo:Q4_K_M` downloads from Hugging Face, resumes, and checks size and sha256 before use.
- `berth pull civitai:VERSION_ID` does the same from CivitAI.
- `berth models` lists the models on the machine with quant, size, parameters, context and last use.
- `berth storage` shows each model root, free space against its floor, and shared operating systems.
- `berth verify` checks pulled models again offline.
- `berth models export ollama` turns a GGUF into an Ollama model.

### Updates

- `berth update` checks the release page, downloads the newest binary and SHA256SUMS, checks the hash, and replaces the binary after you confirm. If a deb, rpm or Arch package installed Berth, it names the package file to install instead.
- The harbor checks GitHub at most once every 24 h for a newer release. `[update] check = false` turns the check off.

### Visibility and control

- `berth status` shows the card, leases, waiters and estimated VRAM.
- `berth doctor` checks the setup and says what to fix, and `berth report` writes a redacted bundle for an issue.
- `berth why ENGINE` explains the last lease: each wait and reason, the grant, each drain, and restarts.
- `berth fit MODEL` says where a request would run now and what the start costs.
- `berth contract ENGINE` prints VRAM, RAM, turn and switch times, marked declared, measured or unknown.
- `berth queue` lists waiters in grant order. `bump`, `prio` and `drop` change one by hand.
- `berth schedule book` books an engine's hours up to 14 days ahead. Agents use `/v1/berth/schedule`, and the harbor SCHEDULE tab shows the week.
- The harbor is a local web UI with leases, charts, the event log, the collisions board and 30 days of history.
- Alerts go to the desktop or a webhook.
- `/metrics` serves Prometheus, and `berth export` writes CSV or JSON.

### Agents and scripts

- `berth skill install` teaches Claude Code, Codex, OpenCode, Hermes Agent and other agents to lease the card.
- Every reporting command takes `--format json|yaml`, writes results to stdout and diagnostics to stderr, and exits 0, 1 or 2 by one rule.

### More hardware

- Multiple GPUs: one berthd governs every card. `berth run --gpu gpu1` puts an engine on one card. [Details](docs/leasing.md#choose-and-name-cards).
- AMD on Linux: RDNA3/RDNA4 and Phoenix APUs work through sysfs and DRM. [Details](docs/install.md#amd-on-linux).

## Preview

<p align="center"><img src="assets/preview-harbor.png" alt="Berth harbor: the CARD tab with the ticket counter, request KPIs, the memory tide and the model timeline" width="900"></p>

The [harbor docs](docs/harbor.md) show the other tabs and explain every panel.

## Platforms

| Platform | Status |
|---|---|
| Linux + NVIDIA | Supported |
| Windows 10/11 + NVIDIA | Experimental |
| Linux + AMD RDNA3/RDNA4, Phoenix APU | Experimental |
| Multiple GPUs | Experimental |
| Intel, Apple | Not supported |

[Install](docs/install.md) covers Windows. [AMD on Linux](docs/install.md#amd-on-linux)
covers AMD. [Choose and name cards](docs/leasing.md#choose-and-name-cards) covers multiple
cards.

## Documentation

The docs also run as a searchable site at <https://t-crypt.github.io/berth/>.

| Page | Covers |
|---|---|
| [Install](docs/install.md) | Release binaries, Linux packages, container, Windows, AMD, config, uninstall |
| [Engines](docs/engines.md) | Every engine Berth reads, API keys, ComfyUI |
| [Leasing, games and holds](docs/leasing.md) | Priorities, drains, claims, holds, schedules, multiple cards |
| [Gateway](docs/gateway.md) | One OpenAI-compatible port, cold starts, park, wake pages |
| [Models](docs/models.md) | Pull, verify, shelves, storage, prefetch |
| [Harbor and telemetry](docs/harbor.md) | Panels, stowaways, alerts, metrics |
| [Interfaces](docs/interfaces.md) | CLI output and exit codes, Prometheus |
| [Benchmarks](docs/benchmarks.md) | Tested hardware, swap times, a month of counts |
| [Roadmap](docs/roadmap.md) | What comes now, next and later, and what Berth will not do |
| [FAQ](docs/faq.md) | Common questions |
| [All docs](docs/README.md) | The full reference index |

## Numbers

On the reference RTX 4090 with 62.5 GiB RAM, one chat request through llama-swap, lease included
(2026-10-23):

- 5.6 s to switch to a 21 GB chat model with the file in the page cache.
- Under 1 s for ComfyUI to park in RAM.
- 13.6 to 16.3 s from ComfyUI to a 27B chat model.

In one month, Berth queued 1,136 requests instead of loading them on top of the holder. It
reported 573 stowaways and caught 4 stalled releases before the card stayed full.

The method and more numbers are in [Benchmarks](docs/benchmarks.md).

## What Berth never does

- Kill a process it did not start, or any process by default.
- Grant a card because a process exited. Only the GPU driver's memory reading grants.
- Call memory reserved when it is only estimated free.
- Take a card on another user's machine without consent. On one machine, your priorities decide.
- Require a cloud account, telemetry upload, or other software.

## Contributing

Issues and pull requests are welcome. [AGENTS.md](AGENTS.md) has the proof command (build,
format, vet, tests, lint) and the rules a change must keep.

## License

[Apache License 2.0](LICENSE). Copyright 2026 Trevin Tindall (T-Crypt). Forks must keep the
[NOTICE](NOTICE) file and the copyright header in each source file, mark the files they change,
and release under their own name. The license does not cover the Berth name, the Pilot mascot or
the artwork in `assets/`. Third-party components: [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).

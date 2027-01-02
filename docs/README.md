# Berth

<p align="center"><img src="https://raw.githubusercontent.com/T-Crypt/berth/main/assets/banner.svg" alt="Berth banner: request, berthd lease, llama.cpp inference on gpu0, release and handoff to ComfyUI." width="100%"></p>

Berth makes your GPU programs take turns. A model server, a ComfyUI workflow, a game and a
render each takes a lease, which is permission to use the card. Berth grants the next lease only
after the GPU driver reports the memory free.

Berth is one Go binary with no cloud account and nothing else to install.

Berth is beta software. It runs daily on an RTX 4090 beside llama-swap, NInfer, Strata, ComfyUI
and games. Linux with NVIDIA is the supported path; AMD, Windows, multi-GPU and VFIO stay
experimental. The [platforms](#platforms) table lists what is tested, and the
[roadmap](roadmap.md) lists what comes next and what Berth will not do.

Berth governs one machine, not a fleet: one to eight GPUs in a workstation or small server. Berth
is not a cluster scheduler, a cloud service or an account system.

The [project README](https://github.com/T-Crypt/berth#readme) has the repository overview. These
docs also run as a searchable site at <https://t-crypt.github.io/berth/>.

## Quick start

```sh
go install github.com/T-Crypt/berth/cmd/berth@latest
berth service install --harbor
berth status
berth run --as llama --priority foreground -- llama-server -m model.gguf --port 8080
```

- Open the harbor at <http://127.0.0.1:9798/>.
- `berth status` shows the card, leases, waiters and estimated VRAM.
- Release binaries, Linux packages, the container image, Windows tasks, manual setup and uninstall: [Install](install.md).
- Pre-release builds and going back to the release: [Testing a pre-release](prerelease.md).
- Engine recipes: [contrib/INTEGRATION.md](https://github.com/T-Crypt/berth/blob/main/contrib/INTEGRATION.md).

## How it works

<p align="center"><img src="https://raw.githubusercontent.com/T-Crypt/berth/main/assets/how-it-works.svg" alt="How Berth works: clients ask for the card, berthd queues them by priority, drains the holder, waits for the GPU driver to report free memory, then grants the lease." width="100%"></p>

1. A program asks for the card through `berth run`, the gateway, ComfyUI's API or a claim.
2. berthd, the daemon, queues the request by priority: `hold`, `foreground`, `interactive`, `batch`.
3. The holder finishes its reply or job. Berth drains it, meaning it stops the holder at a safe point, and waits until the GPU driver reports the memory free.
4. Berth grants the lease and starts the next program. The waiting request gets its answer.

A process that holds VRAM without a lease is a stowaway. Berth reports its PID and memory and
leaves it running.

## Why Berth

Many GPU programs take the card when they start. That fails when:

- two programs load together and one runs out of memory;
- a game or a render starts and leaves no memory for the model;
- a crashed process keeps its memory and the next model will not load.

Berth puts those programs in one queue and grants the card only when the GPU driver reports the
memory free. Details: [Design](design.md) and [FAQ](faq.md).

## Berth and llama-swap

Use both. llama-swap swaps the models it starts from its own config. Berth governs the whole
card, and llama-swap runs under it.

- `berth wire llama-swap --config PATH --write` adds a lease to every model in one pass. `--update` keeps flags you added by hand.
- Berth puts ComfyUI, Ollama, vLLM, games and desktop apps in the same queue.
- Berth grants only after the GPU driver shows the memory free.
- Berth reports a process that holds VRAM without a lease and leaves it running.

Details: [Engines](engines.md) and [FAQ](faq.md).

## What Berth does

### Shares one card

- Engines take turns. Start each one with `berth run`, or let the gateway start it.
- Priorities decide the queue: `hold`, `foreground`, `interactive`, `batch`.
- A waiter sees the reason for the wait and its place in line, not an out-of-memory crash.
- ComfyUI finishes the current image job before the handoff.
- `min_turn = "5m"` keeps an engine on the card for five minutes after a grant. Only a hold takes it sooner.
- Containers work: `--container NAME` for Docker or Podman, `--compose PATH` for a Compose project.
- `learn_size = true` sizes a lease from what the engine has held, so engines that fit share the card.
- If you restart berthd, running engines stay up and re-attach with their leases.

Details: [Leasing](leasing.md) and [Design](design.md).

### Finds your engines

- Berth reads llama.cpp, llama-swap, Ollama, vLLM, SGLang, ComfyUI, Kokoro, LM Studio, KoboldCpp, TabbyAPI and LocalAI on their default ports.
- Add any OpenAI-compatible or custom server by URL or port.

Details: [Engines](engines.md).

### Games, apps and holds

- Games take the card while you play. Berth drains AI engines until you quit.
- Berth detects Steam, Lutris and gamescope games on Linux, and Steam, Epic, GOG, EA, Ubisoft, Xbox and Battle.net games on Windows.
- Berth counts the VRAM Blender, DaVinci Resolve, OBS, Kdenlive, Premiere and After Effects use, without a stowaway report.
- `[[claim]]` in `berth.toml` covers anything else, by name, command line, launcher or container (a Proxmox LXC as `lxc:101`).
- `berth hold` frees the card for a call or a game. Ctrl-C gives it back.
- `berth train` locks one or more cards for a training run. berthd refuses other requests until it exits.
- `berth run --pinned` keeps an app on the card and lets it share.

Details: [Leasing, games and holds](leasing.md#games-apps-and-holds).

### Gateway

- `berth gateway` puts every engine behind one OpenAI-compatible port. Name a model and Berth starts its engine, waits for the load and streams the answer.
- ComfyUI's workflow API goes through the same lease.
- OpenAI, Anthropic and Responses clients work unchanged.
- The gateway serves `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/messages`, `/v1/messages/count_tokens` and `/v1/responses`.
- Wake pages (`--gui-listen`) show who holds the card when you open a stopped engine's UI, with a Launch button.
- Berth requires the node key on every API route. The gateway listens on loopback by default and refuses browser origins.

Details: [Gateway](gateway.md).

### Faster switches

- Engines park in RAM. ComfyUI, vLLM, SGLang and engines that serve the [park protocol](https://github.com/T-Crypt/berth/blob/main/contrib/PARK-PROTOCOL.md) move weights to system memory on a drain and resume from there.
- `cuda-checkpoint` parks engines with no park hook, such as llama.cpp and NInfer. A 23.1 GB NInfer returns in 3.3 s where a reload takes 14 s.
- `whole_machine = true` stops the drained engine and evicts parked engines before the grant, for engines such as Strata.
- Engines can lend part of the card (experimental). An engine that shrinks its cache gives memory to a sized waiter and keeps serving. [Details](gateway.md#lending-part-of-a-card).
- `berth stop ENGINE` drains an engine on purpose, `berth resume ENGINE` puts a parked one back, and `berth reclaim` stops what a stuck release left behind, after you confirm.

Details: [Gateway](gateway.md) and [Benchmarks](benchmarks.md).

### Models

- `berth pull hf:org/repo:Q4_K_M` downloads from Hugging Face, resumes, and checks size and sha256 before use.
- `berth pull civitai:VERSION_ID` does the same from CivitAI.
- `berth models` lists the models on the machine with quant, size, parameters, context and last use.
- `berth storage` shows each model root, free space against its floor, and shared operating systems.
- `berth verify` checks pulled models again offline.
- `berth models export ollama` turns a GGUF into an Ollama model.

Details: [Models](models.md).

### Updates

- `berth update` checks the release page, downloads the newest binary and SHA256SUMS, checks the hash, and replaces the binary after you confirm. If a deb, rpm or Arch package installed Berth, it names the package file to install instead.
- The harbor checks GitHub at most once every 24 h for a newer release. `[update] check = false` turns the check off.

Details: [Install](install.md) and [Testing a pre-release](prerelease.md).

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

Details: [The harbor and telemetry](harbor.md) and [Interfaces](interfaces.md).

### Agents and scripts

- `berth skill install` teaches Claude Code, Codex, OpenCode, Hermes Agent and other agents to lease the card.
- Every reporting command takes `--format json|yaml`, writes results to stdout and diagnostics to stderr, and exits 0, 1 or 2 by one rule.

Details: [Interfaces](interfaces.md) and [Hermes Agent](hermes.md).

### More hardware

- Multiple GPUs: one berthd governs every card. `berth run --gpu gpu1` puts an engine on one card. [Details](leasing.md#choose-and-name-cards).
- AMD on Linux: RDNA3/RDNA4 and Phoenix APUs work through sysfs and DRM. [Details](install.md#amd-on-linux).
- VFIO passthrough stays experimental. [Details](vfio.md).

## Preview

<p align="center"><img src="https://raw.githubusercontent.com/T-Crypt/berth/main/assets/preview-harbor.png" alt="Berth harbor: the CARD tab with the ticket counter, request KPIs, the memory tide and the model timeline" width="900"></p>

The [harbor docs](harbor.md) show the other tabs and explain every panel.

## Platforms

| Platform | Status |
|---|---|
| Linux + NVIDIA | Supported |
| Windows 10/11 + NVIDIA | Experimental |
| Linux + AMD RDNA3/RDNA4, Phoenix APU | Experimental |
| Multiple GPUs | Experimental |
| Intel, Apple | Not supported |

[Windows notes](install.md#windows-notes) cover Windows. [AMD on Linux](install.md#amd-on-linux)
covers AMD. [Choose and name cards](leasing.md#choose-and-name-cards) covers multiple cards.

## Numbers

On the reference RTX 4090 with 62.5 GiB RAM, one chat request through llama-swap, lease included
(2026-10-23):

- 5.6 s to switch to a 21 GB chat model with the file in the page cache.
- Under 1 s for ComfyUI to park in RAM.
- 13.6 to 16.3 s from ComfyUI to a 27B chat model.

In one month, Berth queued 1,136 requests instead of loading them on top of the holder. It
reported 573 stowaways and caught 4 stalled releases before the card stayed full.

The method and more numbers are in [Benchmarks](benchmarks.md).

## What Berth never does

- Kill a process it did not start, or any process by default.
- Grant a card because a process exited. Only the GPU driver's memory reading grants.
- Call memory reserved when it is only estimated free.
- Take a card on another user's machine without consent. On one machine, your priorities decide.
- Require a cloud account, telemetry upload, or other software.

## Documentation

| Page | What it covers |
|---|---|
| [Overview](README.md) | This page: quick start, how Berth works, features, platforms, numbers |
| [Install](install.md) | The agent prompt, manual install, `berth.toml`, uninstall |
| [Testing a pre-release](prerelease.md) | Installing a `vX.Y.Z-rc.N` tag from the `next` branch, and going back to the release |
| [Engines](engines.md) | Every engine Berth reads, API keys, ComfyUI as a suite |
| [Leasing, games and holds](leasing.md) | Priorities, drains, stuck releases, the juggle guard, minimum turns, claims and `berth hold` |
| [Design](design.md) | The lease model parks, lends, many cards and many machines follow, the rules none may break, and the order they ship in |
| [VFIO passthrough](vfio.md) (experimental, Linux) | `berth vfio status`, `berth vfio run`, the IOMMU requirements, an example switch script, a box with two NVIDIA cards |
| [Models](models.md) | `berth pull`, integrity checks, shelves, `berth storage`, the page cache and `berth prefetch` |
| [Gateway](gateway.md) | One OpenAI-compatible port, cold starts, fallbacks, KV snapshots, switch costs, wake pages, park in RAM |
| [Hermes Agent](hermes.md) | Hermes on the gateway, auxiliary models, cold starts, the skill |
| [The harbor and telemetry](harbor.md) | Stowaways, the collisions board, alerts, every harbor panel, what Berth measures |
| [Interfaces](interfaces.md) | The CLI's output contract and exit codes, the harbor's options, Prometheus |
| [Benchmarks](benchmarks.md) | Tested hardware and measured swap times |
| [Roadmap](roadmap.md) | Phases, what each release shipped, what comes next |
| [FAQ](faq.md) | Common questions, Docker engines included |

## Contributing and license

Issues and pull requests are welcome. [AGENTS.md](https://github.com/T-Crypt/berth/blob/main/AGENTS.md)
has the proof command (build, format, vet, tests, lint) and the rules a change must keep.

Engine recipes live in
[contrib/INTEGRATION.md](https://github.com/T-Crypt/berth/blob/main/contrib/INTEGRATION.md). Every
release's changes are in the
[CHANGELOG](https://github.com/T-Crypt/berth/blob/main/CHANGELOG.md). The park protocol is in
[contrib/PARK-PROTOCOL.md](https://github.com/T-Crypt/berth/blob/main/contrib/PARK-PROTOCOL.md).

Berth uses the [Apache License 2.0](https://github.com/T-Crypt/berth/blob/main/LICENSE). Copyright
2026 Trevin Tindall (T-Crypt). Forks must keep the
[NOTICE](https://github.com/T-Crypt/berth/blob/main/NOTICE) file and the copyright header in each
source file, mark the files they change, and release under their own name. The license does not
cover the Berth name, the Pilot mascot or the artwork in `assets/`. Third-party components:
[THIRD_PARTY_NOTICES](https://github.com/T-Crypt/berth/blob/main/THIRD_PARTY_NOTICES).

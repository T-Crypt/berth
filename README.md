<p align="center"><img src="assets/banner.svg" alt="Berth banner: request, berthd lease, llama.cpp inference on gpu0, release and handoff to ComfyUI." width="100%"></p>

<p align="center">
  <a href="https://github.com/T-Crypt/berth/releases"><img src="https://img.shields.io/github/v/release/T-Crypt/berth?color=7ad4f2&amp;labelColor=0a1017" alt="latest release"></a>
  <a href="https://github.com/T-Crypt/berth/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/T-Crypt/berth/ci.yml?branch=main&amp;label=ci&amp;labelColor=0a1017" alt="CI status"></a>
  <img src="https://img.shields.io/badge/go-1.27-7ad4f2?labelColor=0a1017" alt="Go 1.27">
  <img src="https://img.shields.io/badge/runs%20on-linux%20%7C%20windows%20(experimental)-e8b56f?labelColor=0a1017" alt="Linux, Windows experimental">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-7ee8ac?labelColor=0a1017" alt="Apache-2.0"></a>
</p>

<p align="center">
  <a href="#features">Features</a> &nbsp;·&nbsp; <a href="#quick-start">Quick start</a> &nbsp;·&nbsp; <a href="#how-it-works">How it works</a> &nbsp;·&nbsp; <a href="#status">Status</a> &nbsp;·&nbsp; <a href="#documentation">Docs</a>
</p>

# Berth

Berth makes GPU programs take turns. A model server, a ComfyUI workflow, a game and a render each takes a lease, permission to use the card. Berth grants the next lease after the GPU driver reports the memory free.

Berth is one Go binary for one workstation or small server with one to eight GPUs. It needs no cloud account and no other software.

> **Status: beta.** Berth runs beside llama-swap, NInfer, Strata, ComfyUI and games. See [Status](#status) for platform support and the [roadmap](docs/roadmap.md) for what comes next.

## Features

- **Queue and handoff.** `berth run`, the gateway and claims put requests in one queue ordered by `hold`,
  `foreground`, `interactive` and `batch`. berthd drains the holder and grants the next lease after the driver reports the
  memory free. [Leasing](docs/leasing.md)
- **llama-swap and engine discovery.** Berth reads llama.cpp, llama-swap, Ollama, vLLM, SGLang, ComfyUI, Kokoro, LM Studio,
  KoboldCpp, TabbyAPI and LocalAI on their default ports. `berth wire llama-swap --config PATH --write` adds a lease to every
  model in one pass. [Engines](docs/engines.md)
- **Gateway.** One OpenAI-compatible port serves `/v1/chat/completions`, `/v1/messages`, `/v1/responses` and other routes.
  Name a model and Berth starts its engine, waits for the load and streams the answer. [Gateway](docs/gateway.md)
- **Warm switches and park.** Berth moves engine weights to system memory on a drain and resumes them without a reload.
  `cuda-checkpoint` parks engines with no park hook, and `whole_machine = true` evicts parked engines before a grant.
  [Park](docs/gateway.md#park-in-ram-warm-switch)
- **Games, holds, training and schedules.** Berth drains AI engines while you play a Steam, Lutris or gamescope game,
  and returns the card when you quit. `berth hold`, `berth train`, `[[claim]]` entries and `berth schedule book` reserve
  cards for work up to 14 days ahead. [Leasing](docs/leasing.md)
- **Models.** `berth pull hf:org/repo:Q4_K_M` and `berth pull civitai:VERSION_ID` download with resume and sha256 checks.
  `berth models`, `berth storage` and `berth verify` inspect and check local files. [Models](docs/models.md)
- **Harbor and visibility.** The local harbor at <http://127.0.0.1:9798/> shows leases, charts, events, the collisions board
  and 30 days of history. `berth why`, `berth doctor`, `berth report`, `/metrics` and `berth export` cover diagnosis
  and monitoring. [Harbor](docs/harbor.md)
- **Agents and automation.** `berth skill install` teaches Claude Code, Codex, OpenCode and Hermes Agent to lease the card.
  Reporting commands accept `--format json|yaml` and exit 0, 1 or 2 by one rule. [Interfaces](docs/interfaces.md)
- **Hardware.** One berthd governs up to eight GPUs; `berth run --gpu gpu1` picks a card. AMD on Linux covers RDNA3/RDNA4
  and Phoenix APUs. [Install](docs/install.md)
- **Stowaways.** Berth reports a process that holds VRAM without a lease, with its PID and memory, and leaves it running.
  [Harbor](docs/harbor.md)

## Quick start

```sh
go install github.com/T-Crypt/berth/cmd/berth@latest
berth service install --harbor
berth status
berth run --as llama --priority foreground -- llama-server -m model.gguf --port 8080
```

Open the harbor at <http://127.0.0.1:9798/>. `berth status` shows the card, leases, waiters and estimated VRAM.

Release binaries, packages, the container image, Windows tasks and uninstall: [Install](docs/install.md). Engine recipes: [contrib/INTEGRATION.md](contrib/INTEGRATION.md).

## How it works

<p align="center"><img src="assets/how-it-works.svg" alt="How Berth works: clients ask for the card, berthd queues them by priority, drains the holder, waits for the GPU driver to report free memory, then grants the lease." width="100%"></p>

1. A program asks for the card through `berth run`, the gateway, ComfyUI's API or a claim.
2. berthd queues the request by priority: `hold`, `foreground`, `interactive`, `batch`.
3. Berth drains the holder at a safe point and waits until the GPU driver reports the memory free.
4. Berth grants the lease and starts the next program. A process that holds VRAM without a lease is a stowaway, and Berth reports it.

## Status

Supported: Linux + NVIDIA. Experimental: Windows 10/11 + NVIDIA, Linux AMD RDNA3/RDNA4 and Phoenix APU, multiple GPUs, VFIO. Not supported: Intel, Apple.

## Documentation

Search the docs at <https://t-crypt.github.io/berth/>.

- [Install](docs/install.md)
- [Engines](docs/engines.md)
- [Leasing, games and holds](docs/leasing.md)
- [Gateway](docs/gateway.md)
- [Models](docs/models.md)
- [Harbor and telemetry](docs/harbor.md)
- [Interfaces](docs/interfaces.md)
- [Benchmarks](docs/benchmarks.md)
- [Roadmap](docs/roadmap.md)
- [FAQ](docs/faq.md)
- [All docs](docs/README.md)

## Contributing

Issues and pull requests are welcome. [AGENTS.md](AGENTS.md) has the proof command (build, format, vet, tests, lint) and the rules a change must keep.

## License

[Apache License 2.0](LICENSE). Copyright 2026 Trevin Tindall (T-Crypt). Forks must keep the [NOTICE](NOTICE) file and the copyright header in each source file, mark the files they change, and release under their own name. The license does not cover the Berth name, the Pilot mascot or the artwork in `assets/`. Third-party components: [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).

# Roadmap

Berth is the local GPU broker for AI work on one box. It shares one to eight GPUs among
inference servers, ComfyUI, training runs and games. It grants a lease only after the GPU driver
reports the memory free, measures every handoff, survives a daemon restart, and needs no cloud
account.

The scope is one machine. Berth is not a cluster scheduler, a cloud service or an account system.
Keeping the daemon small is the point. The goal is to be the daemon people install when one box
has to host several AI workloads.

One lease core, many scenario adapters. The core is the broker: identity, the queue, the drain
ladder, measured release, parks and lends. Engines, ComfyUI, games, training and VFIO are adapters.
An adapter ships when a tester can run it. The core never grows a special case for a vendor.

## Now

### Gateway out of preview

v0.7.0 shipped the Anthropic routes, the context guard, queue position headers and clear start
failures. Request IDs and documented timeouts followed, and v0.8.1 added stable model aliases.
OpenAI and Anthropic SDK compatibility tests in CI remain. The "(preview)" label comes off
when those pass. Tracked in [#382](https://github.com/T-Crypt/berth/issues/382).

## Next

### Multi-GPU completion

One card for chat, one for ComfyUI, one for a training run, and "any card that fits" for a plain
request. The remaining work is parks and lends per share on a lease that holds several cards
([#189](https://github.com/T-Crypt/berth/issues/189)), placement that knows the cards' topology,
and one base URL per card in every surface.

### Idle lifecycle

The warmth ladder steps an engine from live to parked to stopped by idle time and the next
booking, and `berth why` names each step. A booked run starts its engine at the start of its
hours. Both cut the reload a user feels and the VRAM an idle engine holds.

### Engine compatibility proof

Nightly smoke tests run the engine readers against current llama.cpp, llama-swap, vLLM, SGLang,
ComfyUI and Ollama. A public "works with" matrix records the version tested and the date. The same
run records measured switch costs on the live daemon, parked resume numbers for vLLM and SGLang,
and a standalone `llama-server` started on demand through the gateway.

## Later

- **The park and lend protocol, version 1.** A small spec and a conformance kit an engine can run.
  Adapters in the engines themselves would let Berth stay the neutral broker instead of a wrapper.
- **Package repositories.** Releases after v0.7.0 carry deb, rpm and Arch packages and a container
  image ([Install](install.md#linux-packages)). They have no signature and no apt, dnf or pacman
  repository, so you download each upgrade. The build harness stays the Go toolchain; packages and
  the image are release artifacts.
- **Optional peers.** A model no engine here serves can go to a peer that lists it (`[[peer]]`),
  and a request for a model several peers serve goes to the peer where it is warm or the card is
  free. This is request routing between independent nodes. Each node keeps its own leases and its
  own harbor. There is no fleet control plane.
- **Device names.** A key per device, so the queue and the schedule say "mac" or "pi-pocket", and
  a booking belongs to the device that made it.
- **Cordon persistence.** A cordon survives a berthd restart, once a multi-card user needs it.
  Today a restart clears the cordon.
- **Harbor authentication.** The harbor listens on loopback by default. When an operator exposes
  it, the harbor needs a login before it accepts commands.
- **VFIO on a two-card box.** Keep the other card's berthd from opening the card being switched,
  after a measurement on a real two-card box.
- **Scenes.** Engines that fit together keep part of the card and serve at the same time, so they
  never swap.

## Not planned

- **Organisations.** Single sign-on, role-based access, an audit log, Postgres and regional
  federation are a different product. Berth has no accounts and no multi-tenant control plane.
- **Offers and auto-yield.** A cross-machine compute market needs identities, trust and billing.
  Berth stays a local broker.
- **A fleet control plane.** No join tokens, no central metrics store, no harbor router that owns
  every node. Peers can route a request. They do not merge the nodes into one scheduler.
- **Windows parity.** Windows stays experimental and tester-driven. Fixes from testers are welcome.
  A parity plan is not on the roadmap.
- **Broad hardware promises.** Linux and NVIDIA are supported. AMD on Linux, VFIO, Proxmox
  layouts, multiple GPUs and Windows are experimental. Intel and Apple are not supported. Support
  follows testers.
- **A model hub or a training framework.** `berth pull`, `berth verify` and `berth train` stay
  conveniences around the broker. Berth does not compete with Hugging Face or a trainer.
- **A migration manager, engine installers beyond ComfyUI, and Berth swapping models itself.**
  llama-swap already swaps models well. Berth works beside it.

## Shipped: v0.3, fast swap and proof (2026-10-20)

v0.3.0 went after the cost you feel most, a reload from disk on every switch, and after proof
that Berth holds up when an engine misbehaves. It shipped park in RAM with adapters for ComfyUI,
vLLM and SGLang and an open [park protocol](https://github.com/T-Crypt/berth/blob/main/contrib/PARK-PROTOCOL.md); `berth stop`, `berth resume`
and `berth reclaim`; engines in Docker and Podman; a place and an estimate in every wait reason;
`berth update` and `berth service install`; the page-cache CACHED column and `berth prefetch`;
per-process VRAM on Windows and the test suite on Windows in CI; and the proof kit:
[contrib/chaos](https://github.com/T-Crypt/berth/blob/main/contrib/chaos/README.md), [contrib/bench/swap](https://github.com/T-Crypt/berth/tree/main/contrib/bench/swap), the drain report
form and the [tested hardware](benchmarks.md#tested-hardware) table. v0.3.1 fixed `berth update` answering from
a stale cache. The [CHANGELOG](https://github.com/T-Crypt/berth/blob/main/CHANGELOG.md) has every entry.

## Shipped since: v0.3.6 (2026-10-23)

v0.3.2 and v0.3.3 carried the first Windows testers' reports: the Epic launcher no longer holds the
card from the tray ([#81](https://github.com/T-Crypt/berth/issues/81)), per-process VRAM counts only
the governed card ([#82](https://github.com/T-Crypt/berth/issues/82)), the squatter total stops at
the memory the driver reports in use ([#103](https://github.com/T-Crypt/berth/issues/103)), and a
lease whose `berth run` process dies after attach frees itself
([#104](https://github.com/T-Crypt/berth/issues/104)). The gateway warms the next engine's files
during a drain and serves measured switch costs at `/v1/berth/cost` and `/v1/berth/plan`.

v0.3.4 gives the gateway a keyed API for the card: `/v1/berth/switch`, `/v1/berth/stop` and
`/v1/berth/board`, plus fallback routing to an engine that needs no card. `berth pair` pairs a phone
or browser with the harbor, the groundwork for switching engines from it. Linux AMD support and
`berth vfio` arrive as experimental. On Windows, desktop apps and dwm.exe leave the stowaway list
([#149](https://github.com/T-Crypt/berth/issues/149)) and the CPU meter reads
([#139](https://github.com/T-Crypt/berth/issues/139)). Engine rates hold through a llama.cpp
generation ([#147](https://github.com/T-Crypt/berth/issues/147)), and the `chat` shelf is now `text`
([#148](https://github.com/T-Crypt/berth/issues/148)).

v0.3.5 lets a box with two NVIDIA cards pass one to a VM while the other keeps serving: berthd follows
its card by PCI address, starts while that card is in the VM, and `berth vfio run` ignores engines on
the other card. Hermes Agent gets a `berth skill install` target and a [setup page](hermes.md), and the
skill teaches agents to run workflows across engines on one card. On Windows, logon tasks start without
a console window ([#165](https://github.com/T-Crypt/berth/issues/165)) and `berth service status` reads
them right ([#166](https://github.com/T-Crypt/berth/issues/166)).

v0.3.6 keeps a parked ComfyUI alive when a client renders on its own port and across a berthd restart
([#179](https://github.com/T-Crypt/berth/issues/179)). The gateway serves ComfyUI's port behind Berth, and
ComfyUI jobs sent while the card is in a VM wait on disk and run when it comes back. `berth notify` brings
desktop notifications on Linux, `berth skill install` adds a ComfyUI skill, and background engines run when
the card is free ([#172](https://github.com/T-Crypt/berth/issues/172)). [Swap numbers](benchmarks.md#swap-numbers)
now has page cache, park and `cuda-checkpoint` timings from the RTX 4090.

## Shipped: v0.4, many cards and parks for any engine (2026-10-29)

v0.4.0 puts a whole machine under one berthd. Testers ran it first as pre-releases (`v0.4.0-rc.1` to `rc.8`, see
[Testing a pre-release](prerelease.md)).

- **Many cards.** berthd and `berth service install` govern every card by default (`--gpu all`).
  `berth run --gpu gpu1` puts an engine on one card, `--gpu gpu0,gpu1` holds one lease on several, and
  `berth run --pinned` keeps a training run's cards ([Training runs](leasing.md#training-runs)). The gateway,
  `berth status`, `berth events`, `berth notify`, `/metrics` and the harbor all name the card. One card can go
  to a VM while the others keep serving. A lease on several cards cannot park or lend yet.
- **Parks for any engine.** Engines with no offload call of their own, llama.cpp and NInfer included, park
  in RAM through `cuda-checkpoint` behind `berth run --front`. A stop kills a parked checkpointed engine at once.
  [Park in RAM](gateway.md#park-in-ram-warm-switch) has the setup and the numbers.
- **Engines that need the whole machine.** `whole_machine = true` makes berthd stop what it drains and evict
  parked engines before the grant. Strata is the case it was written for.
- **Lends (experimental).** An engine that can shrink a cache gives part of its card to a sized waiter and keeps
  serving. [Lending part of a card](gateway.md#lending-part-of-a-card) states the rules, and
  [LEND-PROTOCOL.md](https://github.com/T-Crypt/berth/blob/main/contrib/LEND-PROTOCOL.md) is the contract for
  engines.
- **More engines under a lease.** A Docker Compose project runs as one engine, container engines work on
  Windows, and `berth run` warns about a restart policy that brings a container back without a lease.
- **Better readings.** Strata's requests reach the token ledger and the leaderboard under the model its
  `/health` names, a GPU process in a Proxmox LXC container shows as a stowaway named by its container, and
  the harbor and berthd use less CPU and bandwidth.
- **Less wiring by hand.** `berth wire llama-swap` takes `--wait`, keeps the flags you added with `--update`
  and adds `--drain-slots` so a drain waits for the request in flight. `berth run --as NAME` with no command
  runs the entry's `start`, and `[squatters] allow` in `berth.toml` replaces a hand-written `--allow`.
- **Windows.** `berth service install` and `uninstall` end the running tasks, closing the console or logging
  off drains `berth run`, and `berth wire` reads Windows paths.

The [CHANGELOG](https://github.com/T-Crypt/berth/blob/main/CHANGELOG.md) has every entry.

## Shipped: v0.4.1, a base URL per card (2026-11-01)

v0.4.1 lets a client choose the card on a node with several. Testers ran it first as `v0.4.1-rc.1`.

- **One base URL per card.** `/cards/CARD/v1` reaches only the engines on that card, and one model can be served
  on several cards, one engine entry per card.
- **Placement for a plain `/v1` request.** When several cards serve the model, the gateway picks one: the card
  where it already runs, then one where it is parked, then a free card, then one whose holder drains, and last a
  card a VM, a game or a cordon keeps.
- **Cordon a card.** `berth cordon gpu1` stops new grants on the card, holds aside, until `berth uncordon`, so it
  can be drained for maintenance or a VM while the others serve.
- **A card picker on the board.** `GET /v1/berth/board` names each engine's cards and each card's base URL and
  cordon, and the gateway's `/gui/` page names each engine's card.
- **The card for holds, VFIO runs and claims.** `berth hold --gpu`, `berth vfio run --gpu` and `gpu = ...` on a
  `[[claim]]` take only the cards they name on a node with several, so the other cards keep serving.
- **Engines under a systemd slice.** `slice = "NAME.slice"` on an engine entry, or `berth run --slice`, puts the
  engine's scope under that slice's CPU, memory and swap policy on Linux.
- **The harbor.** A CLAIMS panel on the card tab, a rewritten About tab, and a header that no longer clips.
- **Status after a stop.** An engine Berth stopped shows as offline, not unresponsive.

## Shipped: v0.5.0, the switchboard and peers (2026-11-08)

v0.5.0 was tagged first as `v0.5.0-rc.1`.

- **A SWITCH tab in the harbor.** A paired phone switches a card to an engine, stops its holder and loads one
  llama-swap model. A picker narrows the engines to one card.
- **Peers.** A `[[peer]]` entry names another node's gateway on the tailnet. A model no engine here serves goes
  to the first peer that lists it, and leases stay on each node.
- **Batches.** `berth batch ENGINE` keeps the card on one engine while its queue has work, so a run of images
  does not hand the card back between jobs.
- **Lease windows.** `window = "23:00-07:00"` keeps an engine's work to the hours it names.
- **A size per card.** `needs_mib = [18000, 6000]` reserves each card's share of a model split over two cards.
- **RAM for the render.** Park admission keeps room for the RAM a holder or waiter will take back, a parked
  engine is first for the OOM killer, and `berth unpark` and `berth park off` drop parks by hand.
- **Restarts.** A run that started before berthd, or lost it, re-attaches when a daemon answers, and berthd
  logs a refused re-attach with its reason.

## Shipped: v0.6.0, a schedule per card (2026-11-14)

v0.6.0 was tagged first as `v0.6.0-rc.1`.

- **A schedule.** `berth schedule book` books an engine's run, a priority change or downtime on a card, up to 14
  days ahead. Agents book their own runs through `/v1/berth/schedule`, and the harbor's SCHEDULE tab shows the
  week. Hours nobody booked run by priority, then arrival.
- **Training runs.** `berth train` takes whole cards for a fine-tune, refuses every other request on them at once,
  and with `--exclusive` locks the card in the driver.
- **Answers about the card.** `berth fit` ranks where a request would run, `berth contract` lists an engine's
  terms, `berth queue` shows and changes the grant order, and `berth why` tells one lease's story. The gateway
  picks through the same ranking as `berth fit`.
- **Learned sizes.** `learn_size = true` sizes a lease from the engine's measured peak.
- **A yield for ComfyUI jobs that call an LLM** ([#299](https://github.com/T-Crypt/berth/issues/299)), and
  `berth notify` as a Windows tray icon ([#186](https://github.com/T-Crypt/berth/pull/186)).
- **Restarts.** The event log and lease numbers carry on across a berthd restart, a re-attached engine keeps the
  turn it was in, and a drain no longer stops an engine that is still resuming
  ([#275](https://github.com/T-Crypt/berth/issues/275)).

## Shipped: v0.6.1, cleaner handoffs (2026-11-15)

- **No request into a draining engine.** The gateway holds a request while its engine's lease drains, parks or
  releases, instead of sending it to an engine that is stopping.
- **A minimum turn needs a request.** An engine woken by a health probe or a warm-up no longer keeps the card for
  its full `--min-turn` while a real request waits.
- **Busy or unknown.** An engine that reports no in-flight figure reads as unknown, not idle, so a juggle does not
  hand its card over mid-request.

## Shipped: v0.6.2, a restart sees its engine (2026-12-05)

v0.6.2 closes the restart gap where a berthd could grant a second whole-card lease onto a live
`berth run` or `berth train` engine ([#354](https://github.com/T-Crypt/berth/issues/354)). A
`settle` time on a claim keeps a screenshot script or launcher probe from taking the card. A
headless `gamescope` no longer holds it. The gateway sends a streamed error and `[DONE]` as two
events. On Windows, the service tests no longer touch the installed services, and the notify tray
starts without a console window.

## Shipped: v0.7.0, the gateway front door (2026-12-07)

v0.7.0 makes the gateway a front door for inference clients. It proxies the Anthropic messages and
Responses APIs unchanged, accepts the node key in `x-api-key`, refuses a prompt that cannot fit
the engine's context window, and raises one alert when a model answers most requests with a 5xx.
An engine entry can name a `front`, so a checkpointed engine sleeps and wakes behind the gateway.
A batch waiter that waits too long ranks as interactive, and a drain for a higher-priority request
stops at a two-minute ceiling. The release also stops a drain from writing a KV snapshot before a
park, and fixes a stop signal that could leave an engine running without its wrapper. It was
tagged first as `v0.7.0-rc.1`.

## Shipped: v0.8.0, packages and restarts (2026-12-23)

v0.8.0 publishes deb, rpm and Arch packages and a container image beside the static binaries,
adds `berth doctor` and `berth report`, and gives each gateway response a request ID. A
`berth run` that is killed and started again takes over the engine it left, across a berthd
restart too. A run that starts while berthd is down gets its lease only when the card shows
room for it. A small request no longer drains a second engine for memory the driver is about
to free, and a `[[claim]]` can match a container. Berth is now labelled beta. It was tagged
first as `v0.8.0-rc.1`.

## Shipped: v0.8.1, router mode and model aliases (2026-12-27)

v0.8.1 adds llama.cpp router mode, gateway model aliases and a booking fix for clocks that go
back. In router mode the reader follows `/v1/models`, polls only loaded models with autoload
disabled, and keeps an empty router online. Engine `aliases` give a client one model name while
the gateway changes backends. A GPU booking keeps its start and end instants across the
repeated hour.

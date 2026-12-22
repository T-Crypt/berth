# chaos: try to break Berth

`contrib/chaos` is a test kit for Berth's failure handling. An engine that
holds VRAM can misbehave in a few specific ways: ignore the polite stop, run
away from its process group, keep saying it is busy, or exist without a lease.
These scenarios reproduce each one with a small PyTorch program, so you can
check on your own hardware what Berth does, before or after filing an issue.
If you were asked in an issue to run one, this is that place.

## What you need

- One NVIDIA card, with `nvidia-smi` working.
- Python 3 with PyTorch (any version). `hog.py` allocates real tensor memory
  on cuda:0 and holds it.
- Berth installed, and `berth daemon` running.
- Scenario 9 needs a parkable engine: ComfyUI, or vLLM started with
  `--enable-sleep-mode` and `VLLM_SERVER_DEV_MODE=1` (any engine that serves
  the Berth park protocol works too, contrib/PARK-PROTOCOL.md). A hog.py
  process cannot park; it exists so the other scenarios can.

hog.py runs until something stops it. After a scenario, end it yourself:
`pkill -f hog.py` for the ones already gone, and SIGKILL what survived a
drain (`kill -9` the PID from hog.py's own output).

## hog.py

```sh
python hog.py GIB MODE       # MODE: polite | ignore-term | escape-child | busy-slots
```

| Mode | What it does |
|---|---|
| polite | Holds GIB GiB and exits on SIGTERM. |
| ignore-term | Holds GIB GiB and ignores SIGTERM. |
| escape-child | Forks a setsid child that holds the GIB GiB and exits itself. |
| busy-slots | Holds GIB GiB and serves `GET /slots` on `--port` (default 18080) with one slot `is_processing` forever. |

## Scenarios

Every command starts from an empty card except where a scenario says so. Run
each `berth` command in its own terminal. `berth events -f` in a third shows
the log live; the expectations below quote its event kinds.

| # | Scenario | Run | Expected |
|---|---|---|---|
| 1 | Clean drain | `berth run --as a -- python hog.py 8 polite`, then, once a is in, `berth run --as b --priority foreground -- python hog.py 8 polite` | a is asked to drain, gets SIGTERM and exits; b is granted only after the driver shows a's 8 GiB gone. The event log gets `lease.draining`, `lease.released`, `lease.freed`, `lease.granted` in that order. |
| 2 | Ignores SIGTERM | as scenario 1 with `ignore-term` on the first run | SIGTERM goes to a's own process group, nothing happens for the 30 s grace, then SIGKILL goes to that same group. No other process is signalled. After a dies, the handoff is as in scenario 1. |
| 3 | Escaped child | as scenario 1 with `escape-child` on the first run; the parent exits immediately, so start b at any time (`berth run --as b --priority foreground -- python hog.py 8 polite`) | On Linux with a systemd user manager `berth run` execs the engine in its own transient cgroup scope, which every child inherits on fork: a child that leaves the group and reparents stays a's, once a exits the lease turns `stuck` after the 30 s release grace and the log names the child's PID and MiB, and b waits and is told why, never granted `contested` over a stuck lease. `berth reclaim` lists it, and `berth reclaim --yes` stops exactly that child. Nothing stops it on its own. Without a user manager, and on Windows, the run has no scope of its own and only the per-tick descendant records stand, where the old window remains: a child that forks and whose parent exits inside one tick (2 s) before any record shows as a stowaway, and a whole-card b is granted `contested` with a warning. |
| 4 | Stowaway | `python hog.py 8 polite` on its own (no `berth run`), then `berth run --as b --needs-mib 20000 -- python hog.py 4 polite` on a 24 GB card | The hog shows up as a stowaway with 8192 MiB in status, the events log and the harbor. b waits with `squatters hold 8192 MiB`; it is never granted while the hog holds memory, and the hog is never signalled. |
| 5 | Unrelated workload survives | run scenario 2 while `glxgears` (or a game) is running | The kill ladder reaches only a's process group: the unrelated window keeps drawing through every step, and the handoff finishes around it. |
| 6 | Busy forever | `berth run --as a --drain-slots http://127.0.0.1:18080 --drain-max 10m -- python hog.py 8 busy-slots`, then `berth run --as b --priority foreground -- sleep 30` | The drain waits on a's `/slots`, which is busy forever. Without `drain_max` b waits for `preempt_after` (default 2m), then the wrapper says `a still busy after 2m0s (1 slot processing); draining anyway for b (foreground) needs the card` and runs the normal ladder, so b gets the card. With a smaller `drain_max` (the flag, or `drain_max` in a's berth.toml entry) the wait ends after that long instead. |
| 7 | Daemon restart mid-lease | scenario 1; while a holds the card, `systemctl --user restart berthd` (or stop and start the daemon yourself) | a keeps running, its wrapper re-dials and re-attaches within the restart window, and its lease is active again. A b started in between is granted nothing until the re-attach; then it takes the card as in scenario 1. |
| 7b | `berth run` killed | scenario 1; while a holds the card, `kill -9` a's `berth run`, then run a's command again | `hog.py` keeps its PID. The new run says `took over a (pid N)`, status shows one lease for a, and a waiting b then drains it as in scenario 1. |
| 8 | Containerized engine | `berth run --as comfyui -- python hog.py 8 polite`, then `berth run --as vllm --container vllm --priority foreground -- docker run --rm --name vllm --gpus all -v $PWD:/kit python:3.11-slim python /kit/hog.py 16 polite`, then `berth run --as comfyui2 --priority foreground -- python hog.py 8 polite` | The dockerized hog is never a stowaway: containerd-shim parents it, so the tree cannot reach it, but the lease named the container and Berth attributes its memory to the vllm lease from its first sighting. The drain stops the container with `docker stop -t 30 vllm` (the image's own SIGTERM, then SIGKILL) instead of signalling the wrapper, and the next grant waits for the driver to show the container's 16 GiB gone. A container Berth did not start stays a stowaway, reported by container id, never signalled. |
| 9 | Parked engine beside a grant | Start a parkable engine under a lease with `park = "hook"` in its berth.toml entry: ComfyUI (`berth run --as comfyui -- python main.py --port 8188`), vLLM started with `--enable-sleep-mode` and `VLLM_SERVER_DEV_MODE=1`, or any engine that serves the Berth park protocol (contrib/PARK-PROTOCOL.md) with no URLs. Once it holds the card, `berth run --as b --priority foreground -- python hog.py 8 polite`; then send the parked engine a request (a prompt through the gateway, a job queued in the ComfyUI UI) | The drain asks the engine to park instead of stopping it: `lease.parked` names the weights now in RAM and the residual still on the card, the engine is never signalled, and the lease keeps its place in the queue. b is granted beside it, its `lease.granted` saying `beside parked comfyui (N MiB)`, while the parked residual stays within `park_residual_max` (2 GiB); above that the parked engine gives way first (`lease.park_evicted`, least recently parked first) and b takes the empty card. The parked engine's request resumes it: `lease.resumed`, the weights back on the card, the engine answers, and b is the one drained in its turn when the card is wanted again. |

Three more scenarios run only as tests, because they are hard to time by hand:

| # | Scenario | Test | Expected |
|---|---|---|---|
| 10 | Driver reset | `TestChaosScenario10DriverReset` | The driver stops answering and comes back with an empty process list. The holder keeps its lease until it ends, and the waiter is granted after that. |
| 11 | OOM kill | `TestChaosScenario11OOMKill` | The kernel kills an engine and its `berth run`. The waiter is granted only after the driver stops listing the dead process. |
| 12 | berthd dies mid-grant | `TestChaosScenario12DaemonKilledMidGrant` | berthd dies between the grant and the engine's start. The engine starts, re-attaches to the next berthd, and nobody else is granted the card before that. |

## Report a run

Results, including the ones where Berth fell over, are welcome as issues.
Use the [drain report issue form](https://github.com/T-Crypt/berth/issues/new?template=drain-report.yml).
It collects: which scenario, pass / fail / other, the GPU and its VRAM, the
driver version (`nvidia-smi` prints it), the OS, the engines on the card,
the berth version (`berth version`) and the event log around the run
(`berth events --format json`). Capture the events output before you restart
anything, and paste it whole.

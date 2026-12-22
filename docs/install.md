# Install

Two ways: hand it to your coding agent, or do it yourself. Both end in the same place: the
daemon running as a user service, your engines wrapped in `berth run`, and the harbor UI on
<http://127.0.0.1:9798/>.

## Option 1: have your agent install it

Paste this into Claude Code, Codex, Cursor, OpenCode or any coding agent that can run shell
commands on the machine with the GPU:

```text
Install Berth (https://github.com/T-Crypt/berth), a VRAM lease broker for NVIDIA GPUs, on this
Linux machine, following its README and contrib/INTEGRATION.md. Steps:

1. Check prerequisites: Linux, an NVIDIA driver with `nvidia-smi` working, systemd user
   services. Stop and tell me if any is missing.
2. Download the latest release binary for this CPU (berth-linux-amd64 or berth-linux-arm64)
   and its SHA256SUMS from https://github.com/T-Crypt/berth/releases/latest, verify the
   checksum, and install it as ~/.local/bin/berth. (If Go 1.27+ is installed you may instead
   run: go install github.com/T-Crypt/berth/cmd/berth@latest.) Run `berth version`.
3. Run `berth service install --harbor`. It writes the systemd user units
   (the files in contrib/) with your binary's path in place of the one they
   name, and starts them; a unit file that already differs is kept as .bak
   (on Windows: a task whose XML differs). Confirm with `berth status`.
4. Find the inference engines on this machine (llama.cpp, llama-swap, Ollama, vLLM, SGLang,
   ComfyUI, LM Studio, KoboldCpp, TabbyAPI, LocalAI and so on): what runs them (systemd unit,
   llama-swap config, script) and on which port. Show me the list before changing anything.
5. For each engine I approve, wrap its start command in `berth run` as contrib/INTEGRATION.md
   shows (ComfyUI: contrib/comfyui.service with --drain-comfyui; Ollama: a systemd override of
   `ollama serve`). For llama-swap, wire the whole roster in one pass instead of one model at a
   time: `berth wire llama-swap --config <llama-swap config> --write` keeps a backup beside the
   file, keeps each model's original command, and `--check` exits 1 when a model is unwired. After
   a Berth upgrade, `--write --update` rewrites the flags wire writes and keeps any you added by hand.
   Ask me which engine wins the card (--priority foreground) and which waits (interactive or
   batch). Back up every file before you edit it and tell me how to undo each change.
6. Engines on non-default ports or other machines: add [[engine]] entries or
   [engines] discover_ports / discover_hosts to ~/.config/berth/berth.toml, then run
   `berth config check` and `berth engine check`.
7. Restart what you changed, then show me `berth status` with each engine leased and read,
   and the harbor at http://127.0.0.1:9798/. Do not expose the harbor beyond loopback unless
   I ask; it has no authentication.
```

The agent asks before it wraps anything, and every change it makes has an undo.

## Option 2: manual

**1. The binary.** Download `berth-linux-amd64` (or `-arm64`) and `SHA256SUMS` from the
[latest release](https://github.com/T-Crypt/berth/releases/latest):

```sh
cd /tmp
curl -fLO https://github.com/T-Crypt/berth/releases/latest/download/berth-linux-amd64
curl -fLO https://github.com/T-Crypt/berth/releases/latest/download/SHA256SUMS
sha256sum --check --ignore-missing SHA256SUMS
install -Dm755 berth-linux-amd64 ~/.local/bin/berth
berth version
```

Or build it: `go install github.com/T-Crypt/berth/cmd/berth@latest` (Go 1.27+, no C toolchain).
Releases after v0.7.0 also carry [Linux packages](#linux-packages).

On Windows 10 or 11, download `berth-windows-amd64.exe` and `SHA256SUMS` from the same release.
Compare the hash PowerShell prints with the line in `SHA256SUMS`, then save the file as `berth.exe`
in a folder on your `PATH`, such as `%LOCALAPPDATA%\Programs\berth`:

```powershell
(Get-FileHash .\berth-windows-amd64.exe -Algorithm SHA256).Hash.ToLower()
```

To update later, run `berth update`, then `berth service install` again so the tasks start the new
binary.

**2. The daemon and the UI** (one per machine). `berth service
install --harbor` does this on both platforms; by hand, on Linux, they are
systemd user units from `contrib/`:

```sh
mkdir -p ~/.config/systemd/user
cp contrib/berthd.service contrib/berth-harbor.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now berthd berth-harbor
berth status            # the card, leases, stowaways, the engines and their estimated VRAM
```

On Windows, `berth service install --harbor` creates Task Scheduler logon tasks under `\Berth\`
that run in your session without admin rights, and starts them. Each task writes its log under the
state directory, and `berth service status` prints where. `berth service uninstall` stops the running
berthd, harbor and gateway before it deletes their tasks, and `berth service install` over an existing
install stops each task before it starts it again.

berthd governs every card it finds. On a machine with one card that changes nothing. To govern fewer
cards, pass `--gpu` to `berth service install` or `berth daemon` (`--gpu 0` for the first card alone).

Open <http://127.0.0.1:9798/>. Engines on their default ports appear on their own.

**3. Wrap your engines** so they lease the card instead of grabbing it. The pattern:

```sh
berth run --as <name> --priority <batch|interactive|foreground> -- <the engine's command>
```

Per-engine recipes (llama-swap, llama.cpp, Ollama, ComfyUI, vLLM, SGLang, custom) are in
[contrib/INTEGRATION.md](https://github.com/T-Crypt/berth/blob/main/contrib/INTEGRATION.md).

**4. Optional configuration** in `~/.config/berth/berth.toml` (on Windows,
`%AppData%\berth\berth.toml`); validate with `berth config check`. On Windows, berthd's
socket is `%LOCALAPPDATA%\berth\berth.sock`, and its state files and service logs are under
`%USERPROFILE%\.local\state\berth`.

```toml
[metrics]
listen = "127.0.0.1:9797"      # Prometheus text, loopback only

[harbor]
# listen = "127.0.0.1:9798"    # where `berth harbor` listens; a LAN address exposes the web UI (no auth)

[engines]
# discover = true              # default: probe the well-known engine ports every minute
# discover_ports = [9123]      # extra ports to probe
# discover_hosts = ["192.168.1.40"]

[squatters]
# allow = ["chrome"]           # process names that are never squatters, so a browser does not keep the card from being free

[[engine]]                     # anything discovery does not find, on any port
name = "llama-swap"
type = "llama-swap"
url  = "http://127.0.0.1:9090"

[alerts]
[alerts.queue]
warn = 4
crit = 10

[models]
# dirs = ["/mnt/d/models"]   # the roots berth models scans and pull writes into

[library]
# free_floor = 0.10          # keep this fraction of every root free; 0 turns it off

[[library.root]]             # what a root holds and shares
path   = "/mnt/d/models"
shelf  = "image"             # text | image | audio; beats what the files say
shared = "windows"           # the other side of a shared root, shown by berth storage
```

## Linux packages

Releases after v0.7.0 carry a deb, an rpm and an Arch package for amd64 and arm64, beside the
binaries and in the same `SHA256SUMS`. Download the file for your distribution and `SHA256SUMS` from
the [latest release](https://github.com/T-Crypt/berth/releases/latest), then:

```sh
sha256sum --check --ignore-missing SHA256SUMS
sudo dpkg -i ./berth-linux-amd64.deb              # Debian, Ubuntu
sudo dnf install ./berth-linux-amd64.rpm          # Fedora and relatives
sudo pacman -U ./berth-linux-amd64.pkg.tar.zst    # Arch
```

The packages have no signature yet, so the checksum is your check. On Fedora 45, `rpm -i` refuses an
unsigned file; `dnf install` takes it.

A package installs `/usr/bin/berth`, the license files under `/usr/share/licenses/berth`, and the
systemd user units under `/usr/lib/systemd/user`. It starts and enables nothing. Start the daemon and
the harbor as your own user:

```sh
systemctl --user enable --now berthd berth-harbor
```

- The packaged `berthd` unit governs every card. To change its flags, use `systemctl --user edit berthd`,
  or run `berth service install` with the flags you want. `berth service install` writes units to
  `~/.config/systemd/user`, and systemd prefers those to the packaged ones. If berthd was already
  running, run `systemctl --user restart berthd` to apply the new flags.
- **Moving from `~/.local/bin/berth`:** remove that binary, run `/usr/bin/berth service install --harbor`
  so your units name the new path, then restart `berthd` and `berth-harbor`.
- **Upgrades:** install the newer package file, then run `systemctl --user daemon-reload` and restart the
  services. `berth update` does not replace a packaged binary. It names the file to download and the
  command to run.
- **Uninstall:** run `berth service uninstall` as your user, then remove the `berth` package.

## Container

**Use the host binary if you can.** Engines, the gateway and `berth run` live on the host, so the image
replaces one static file and needs most of the host opened up to it. Releases after v0.7.0 push
`ghcr.io/t-crypt/berth` for amd64 and arm64, for people who run every daemon in a container.

> **Not tested on a GPU.** The tests ran the image's daemon with a stand-in `nvidia-smi` script and a
> host `berth run`. If you run it on a real card, please report what `berth status` shows.

You need Docker, the [NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html)
and a `berth` binary on the host for `berth run` and `berth status`. Stop a host berthd first: one
daemon governs a card.

```sh
mkdir -p ~/.local/state/berth/run ~/.config/berth
docker run -d --name berthd --restart unless-stopped \
  --gpus all --pid host --cgroupns host --network host \
  --user "$(id -u):$(id -g)" \
  -v ~/.local/state/berth/run:/run/berth \
  -v ~/.local/state/berth:/var/lib/berth \
  -v ~/.config/berth:/etc/berth:ro \
  ghcr.io/t-crypt/berth:latest

export BERTH_SOCKET=~/.local/state/berth/run/berth.sock
berth status
```

| Option | Why berthd needs it |
|---|---|
| `--gpus all` | The toolkit mounts the host's `nvidia-smi` and driver library. Without them berthd exits 2 with `no supported GPU backend`. |
| `--pid host` | Berth knows a process by its host PID and start time. Without this it cannot see an engine's child processes or a game. |
| `--cgroupns host` | Berth reads the container and scope of a process from host cgroup paths. |
| `--network host` | Engines, `/metrics` and the harbor listen on loopback. The container's own loopback reaches none of them. |
| `--user` | berthd creates the socket with mode 0600, so only the user it runs as can connect. Use the user who runs the engines. |
| `/run/berth` | The socket and the records `berth run` leaves for a restarted daemon. Mount the directory, not the socket file, because berthd creates the socket again at each start. |
| `/var/lib/berth` | The event log, card-hours, schedule and pairings. |
| `/etc/berth` | `berth.toml`. |

Set `BERTH_SOCKET` for every host program that calls `berth`: your shell, the engines' units, the harbor
and the gateway. A `berth run` that looks at the default socket finds no daemon and starts its engine
unprotected.

What works, from the tests with the stand-in: a host `berth run` takes a lease and berthd counts its
memory, a `gamescope` on the host takes the card, and the harbor page loads from a second container.

What does not work in the container:

- **Starting engines.** `berth run` and `berth gateway` start engines as their own children, so inside the
  image they would start them in the container, where your engines are not installed. Run both on the host.
- **systemd scopes.** The image has no `systemd-run` and no user manager. A host `berth run` still puts its
  engine in a scope.
- **`berth service`, `berth vfio` and `berth notify`.** The image has no `systemctl` or `notify-send`, and
  Docker mounts `/sys` read-only. A webhook works for alerts.
- **Container names.** The image has no `docker` or `podman`, so a stowaway in a container shows its short ID.
  `berth run --container` resolves names on the host and is not affected.
- **The harbor's SWITCH tab.** It needs the gateway's key from `~/.config/berth/api.key`. Run the harbor on
  the host.
- **`berth update`.** Pull the new image instead.

`berth reclaim`, parked engines and AMD cards are untested in the container.

## Windows notes

Windows 10/11 with an NVIDIA GPU is experimental. Leases, process attribution, job-object
drains and game claims work, and the test suite runs on Windows in CI.

- `berth service install` creates Task Scheduler logon tasks that run in your session without
  admin rights.
- Per-process VRAM comes from the GPU Process Memory counter, the source Task Manager uses. It
  also lists graphics apps and games that `nvidia-smi` omits.
- Host RAM and the page file come from `GlobalMemoryStatusEx`, and free root space from
  `GetDiskFreeSpaceEx`.
- There is no packaged installer and no locked-down control pipe yet.
- `contrib/windows/check.ps1` compares Berth's per-process VRAM with Task Manager's and writes
  a report for the drain report form.

See [contrib/windows](https://github.com/T-Crypt/berth/blob/main/contrib/windows/README.md) for
the checklist.

## AMD on Linux

Linux AMD RDNA3/RDNA4 discrete cards and Phoenix APUs such as the 780M work through the
kernel's amdgpu sysfs and DRM `fdinfo`. No ROCm install, `amd-smi`, root access or monitoring
service is needed. Support is experimental.

Select the AMD probe, or let `auto` pick it on an AMD-only host:

```sh
berth daemon --gpu-backend amd --gpu 0
# Or install the user service with that selection:
berth service install --harbor --gpu-backend amd --gpu 0
```

- `--gpu N` is Linux DRM `cardN`, not a HIP/ROCm ordinal.
- The probe matches processes by PCI address, not PID alone.
- On a machine with both vendors, `auto` keeps the NVIDIA probe when `nvidia-smi` is installed.
  Pass `--gpu-backend amd` to govern the AMD card.
- `--gpu-backend` selects what Berth observes, not where the engine loads. Set the engine's GPU
  placement separately.
- APUs keep reserved UMA VRAM and shared-RAM GTT separate. Use exclusive leases (omit
  `--needs-mib`).
- New APU admissions need host RAM above `--headroom-mib` (default 2048 MiB).
- APU parking is not supported. Engines use the normal drain.
- Other APU generations and AMD on Windows are not supported.

See [scope and validation](https://github.com/T-Crypt/berth/blob/main/contrib/amd/README.md)
for the checks and the hardware validation status.

**Uninstall:** `systemctl --user disable --now berthd berth-harbor`, remove the two unit
files and `~/.local/bin/berth`, and take `berth run ... --` off any engine command you
wrapped. History lives in `~/.local/state/berth/`.

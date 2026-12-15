// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package claims

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

func compiled(t *testing.T, rs ...Rule) []Rule {
	t.Helper()
	for i := range rs {
		if err := rs[i].Compile(); err != nil {
			t.Fatal(err)
		}
	}
	return rs
}

// A Steam session: steam -> reaper -> proton -> the game. Only the game side
// of reaper is the game; steam and reaper themselves are not. Beside it the
// REAPER DAW, also "reaper", starts GTK's sandboxed image loader (#171):
// none of that is a game.
var steam = []Proc{
	{PID: 1, Name: "systemd"},
	{PID: 10, Name: "steam", Parent: 1},
	{PID: 20, Name: "reaper", Argv0: "reaper", Parent: 10,
		Cmdline: "/home/u/.local/share/Steam/ubuntu12_32/reaper SteamLaunch AppId=1245620 -- /home/u/.local/share/Steam/ubuntu12_32/steam-launch-wrapper -- proton waitforexitandrun eldenring.exe"},
	{PID: 70, Name: "reaper", Argv0: "reaper", Parent: 1, Cmdline: "reaper -nosplash"},
	{PID: 80, Name: "bwrap", Argv0: "bwrap", Parent: 70, Cmdline: "bwrap --unshare-all --die-with-parent glycin-image-rs"},
	{PID: 90, Name: "glycin-image-rs", Argv0: "glycin-image-rs", Parent: 80, Cmdline: "glycin-image-rs --dbus-fd 3"},
	{PID: 30, Name: "proton", Parent: 20},
	{PID: 40, Name: "eldenring.exe", Argv0: "eldenring.exe", Parent: 30, Cmdline: `Z:\game\eldenring.exe`},
	{PID: 50, Name: "blender", Argv0: "blender", Parent: 1},
	{PID: 60, Name: "python3", Argv0: "python3", Parent: 1, Cmdline: "python3 train.py --epochs 3"},
}

func TestBuiltinMatches(t *testing.T) {
	m := Match(compiled(t, Builtin()...), steam)
	if got := pids(m["steam-game"]); len(got) != 2 || got[0] != 30 || got[1] != 40 {
		t.Fatalf("steam-game = %v, want [30 40]", got)
	}
	if got := pids(m["blender"]); len(got) != 1 || got[0] != 50 {
		t.Fatalf("blender = %v", got)
	}
	if len(m) != 2 {
		t.Fatalf("unexpected matches: %v", m)
	}
}

// A headless gamescope is a capture or CI harness, not a game: it must not
// take the card away from its holder (#337).
func TestBuiltinGamescopeSkipsHeadless(t *testing.T) {
	ps := []Proc{
		{PID: 10, Name: "gamescope", Argv0: "gamescope", Parent: 1,
			Cmdline: "gamescope --backend headless -W 1920 -H 1080 -- true"},
		{PID: 11, Name: "gamescope", Argv0: "gamescope", Parent: 1,
			Cmdline: "gamescope -w 2560 -h 1440 -f -- %command%"},
	}
	m := Match(compiled(t, Builtin()...), ps)
	if got := pids(m["gamescope"]); len(got) != 1 || got[0] != 11 {
		t.Fatalf("gamescope = %v, want [11]: the headless capture harness holds nothing", got)
	}
}

func TestCmdlineAndFirstRuleWins(t *testing.T) {
	rs := compiled(t,
		Rule{Name: "training", Cmdline: `train\.py`, Action: ActionHold},
		Rule{Name: "python", Exe: []string{"PYTHON*"}, Action: ActionTrack},
	)
	m := Match(rs, steam)
	if len(m["training"]) != 1 || len(m["python"]) != 0 {
		t.Fatalf("first matching rule must own the process: %v", m)
	}
}

// cgroups is what /proc/<pid>/cgroup reads for each process in
// containerProcs, from a PVE 9.2 host on cgroup v2 (#128) and the docker,
// podman and containerd shapes Berth already parses.
var cgroups = map[int]string{
	100: "0::/lxc/100/ns/init.scope\n",
	101: "0::/lxc/100/ns/system.slice/cron.service\n",
	102: "0::/lxc.monitor/100\n",
	103: "0::/lxc/100/ns/system.slice/docker-" + dockerID + ".scope\n",
	104: "0::/lxc/101/ns/system.slice/ollama.service\n",
	105: "0::/user.slice/user-1000.slice/session-2.scope\n",
	106: "12:memory:/docker/" + strings.Repeat("ab", 32) + "\n0::/\n",
	107: "0::/machine.slice/libpod-" + strings.Repeat("cd", 32) + ".scope/container\n",
	108: "0::/kubepods.slice/cri-containerd-" + strings.Repeat("ef", 32) + ".scope\n",
}

const dockerID = "3f2a9c1b0d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0a"

var containerProcs = []Proc{
	{PID: 100, Name: "init", Argv0: "init", Parent: 102, Cmdline: "/sbin/init"},
	{PID: 101, Name: "cron", Argv0: "cron", Parent: 100, Cmdline: "/usr/sbin/cron -f"},
	{PID: 102, Name: "lxc-start", Argv0: "lxc-start", Parent: 1, Cmdline: "/usr/bin/lxc-start -F -n 100"},
	{PID: 103, Name: "python3", Argv0: "python3", Parent: 1, Cmdline: "python3 train.py"},
	{PID: 104, Name: "ollama", Argv0: "ollama", Parent: 1, Cmdline: "/usr/local/bin/ollama serve"},
	{PID: 105, Name: "ollama", Argv0: "ollama", Parent: 1, Cmdline: "ollama serve"},
	{PID: 106, Name: "vllm", Argv0: "python3", Parent: 1, Cmdline: "python3 -m vllm.entrypoints.openai.api_server"},
	{PID: 107, Name: "comfyui", Argv0: "python", Parent: 1, Cmdline: "python main.py"},
	{PID: 108, Name: "triton", Argv0: "tritonserver", Parent: 1, Cmdline: "tritonserver"},
}

// fakeCgroups points the container lookup at cgroups for one test.
func fakeCgroups(t *testing.T) {
	t.Helper()
	old := containerOf
	t.Cleanup(func() { containerOf = old })
	containerOf = func(pid int) (string, bool) {
		cg, ok := cgroups[pid]
		if !ok {
			t.Errorf("container lookup for pid %d, which has no cgroup fixture", pid)
			return "", false
		}
		return procs.ContainerFromCgroup(strings.NewReader(cg))
	}
}

// #128: a rule matches on the container a process runs in, read from its
// cgroup. lxc-start's monitor is not in the container; docker inside an LXC
// is the docker container, not the LXC.
func TestContainerMatches(t *testing.T) {
	fakeCgroups(t)
	for _, tt := range []struct {
		name string
		rule Rule
		want []int
	}{
		{"one lxc", Rule{Name: "ct100", Container: []string{"lxc:100"}}, []int{100, 101}},
		{"any lxc", Rule{Name: "lxc", Container: []string{"LXC:*"}}, []int{100, 101, 104}},
		{"exe in an lxc", Rule{Name: "ollama", Exe: []string{"ollama"}, Container: []string{"lxc:101"}}, []int{104}},
		{"cmdline in an lxc", Rule{Name: "ct100-init", Cmdline: `^/sbin/init`, Container: []string{"lxc:100"}}, []int{100}},
		{"docker in an lxc, short id", Rule{Name: "docker", Container: []string{"3f2a9c1b0d4e*"}}, []int{103}},
		{"docker v1, full id", Rule{Name: "v1", Container: []string{strings.Repeat("ab", 32)}}, []int{106}},
		{"podman and containerd", Rule{Name: "oci", Container: []string{"cdcd*", "efef*"}}, []int{107, 108}},
		{"no such container", Rule{Name: "none", Container: []string{"lxc:999"}}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := Match(compiled(t, tt.rule), containerProcs)
			if got := pids(m[tt.rule.Name]); !slices.Equal(got, tt.want) {
				t.Fatalf("%s matched %v, want %v", tt.rule.Name, got, tt.want)
			}
		})
	}
	// Match reads containers into its own copy, never the caller's slice.
	if containerProcs[0].Container != "" {
		t.Fatalf("Match wrote %q into the caller's process", containerProcs[0].Container)
	}
}

// The scan reads no cgroup unless a rule matches on container.
func TestContainerNotReadWithoutARule(t *testing.T) {
	old := containerOf
	t.Cleanup(func() { containerOf = old })
	containerOf = func(pid int) (string, bool) {
		t.Fatalf("container read for pid %d with no container rule", pid)
		return "", false
	}
	Match(compiled(t, Builtin()...), containerProcs)
}

func TestCompileRejects(t *testing.T) {
	for _, r := range []Rule{
		{},
		{Name: "x"},
		{Name: "x", Exe: []string{"a"}, Action: "kill"},
		{Name: "x", Cmdline: "("},
		{Name: "x", Exe: []string{"["}},
		{Name: "x", Container: []string{"lxc:[1"}},
		{Name: "x", Exe: []string{"a"}, ParentCmdline: "SteamLaunch"},
		{Name: "x", Parent: []string{"reaper"}, ParentCmdline: "("},
		{Name: "x", Exe: []string{"a"}, GPU: "card 1"},
		{Name: "x", Exe: []string{"a"}, GPU: "gpu1", Action: ActionTrack},
		{Name: "x", Exe: []string{"a"}, Settle: -time.Second},
		{Name: "x", Exe: []string{"a"}, Action: ActionTrack, Settle: time.Second},
	} {
		if err := r.Compile(); err == nil {
			t.Errorf("%+v compiled", r)
		}
	}
}

type fakeBroker struct {
	mu      sync.Mutex
	tracked map[int]string
	states  []proto.Claim
	asked   []broker.Request
	events  []string
	held    chan struct{}
}

func (f *fakeBroker) Acquire(ctx context.Context, r broker.Request, _ func(string)) (*broker.Lease, error) {
	f.mu.Lock()
	f.asked = append(f.asked, r)
	f.mu.Unlock()
	f.held <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (f *fakeBroker) SetClaims(t map[int]string, s []proto.Claim) {
	f.mu.Lock()
	f.tracked, f.states = t, s
	f.mu.Unlock()
}
func (f *fakeBroker) Note(e proto.Event) {
	f.mu.Lock()
	f.events = append(f.events, e.Kind)
	f.mu.Unlock()
}

// #337: a hold waits for its match to last the rule's settle time before it
// drains anyone. A process that lives a few seconds, a screenshot harness or
// a launcher probe, never takes the card from its holder.
func TestWatcherHoldSettles(t *testing.T) {
	shot := []Proc{{PID: 10, Name: "python3", Argv0: "python3", Parent: 1, Cmdline: "python3 shot.py"}}
	newWatcher := func(t *testing.T, procs *[]Proc) (*Watcher, *fakeBroker) {
		t.Helper()
		fb := &fakeBroker{held: make(chan struct{}, 4)}
		w := &Watcher{Cards: []Broker{fb}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			Scan: func() ([]Proc, error) { return *procs, nil }, holds: map[string]*hold{}}
		w.Rules = compiled(t, Rule{Name: "shot", Cmdline: `shot\.py`, Settle: 3 * time.Second})
		return w, fb
	}
	held := func(t *testing.T, fb *fakeBroker) bool {
		t.Helper()
		select {
		case <-fb.held:
			return true
		case <-time.After(200 * time.Millisecond):
			return false
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Run("waits for the settle", func(t *testing.T) {
		procs := shot
		w, fb := newWatcher(t, &procs)
		t0 := time.Now()
		w.Tick(ctx, t0)
		w.Tick(ctx, t0.Add(2*time.Second))
		if held(t, fb) {
			t.Fatal("hold started before the match settled")
		}
		w.Tick(ctx, t0.Add(3*time.Second))
		if !held(t, fb) {
			t.Fatal("hold did not start once the match settled")
		}
	})

	t.Run("a gap restarts the clock", func(t *testing.T) {
		procs := shot
		w, fb := newWatcher(t, &procs)
		t0 := time.Now()
		w.Tick(ctx, t0)
		procs = nil
		w.Tick(ctx, t0.Add(2*time.Second))
		procs = shot
		w.Tick(ctx, t0.Add(3*time.Second))
		w.Tick(ctx, t0.Add(5*time.Second))
		if held(t, fb) {
			t.Fatal("hold started on time that ran before the gap")
		}
		w.Tick(ctx, t0.Add(6*time.Second))
		if !held(t, fb) {
			t.Fatal("hold did not start once the match settled after the gap")
		}
	})
}

// A hold claim names its process for the broker too, so the card memory is
// counted with the claim and the process is not reported as a stowaway.
func TestWatcherHoldIsTracked(t *testing.T) {
	ps := []Proc{{PID: 50, Name: "llama-perplexity", Argv0: "llama-perplexity", Parent: 1,
		Cmdline: "llama-perplexity -m model.gguf"}}
	fb := &fakeBroker{held: make(chan struct{}, 4)}
	w := &Watcher{Cards: []Broker{fb}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Scan: func() ([]Proc, error) { return ps, nil }, holds: map[string]*hold{}}
	w.Rules = compiled(t, Rule{Name: "quantlab", Cmdline: `llama-perplexity`, Action: ActionHold})
	w.Tick(context.Background(), time.Now())
	fb.mu.Lock()
	got := fb.tracked[50]
	fb.mu.Unlock()
	if got != "quantlab" {
		t.Errorf("tracked = %q, want quantlab", got)
	}
}

// A track claim names memory and drains nothing, so its settle time is a
// contradiction the daemon refuses at load.
func TestCompileRejectsSettleOnTrack(t *testing.T) {
	r := Rule{Name: "x", Exe: []string{"a"}, Action: ActionTrack, Settle: time.Second}
	if err := r.Compile(); err == nil || !strings.Contains(err.Error(), "settle") {
		t.Fatalf("err = %v, want settle named", err)
	}
}

// A hold starts on the first match, survives a gap shorter than the linger,
// and ends once the game has been gone for the linger.
func TestWatcherHoldLifecycle(t *testing.T) {
	procs := steam
	fb := &fakeBroker{held: make(chan struct{}, 4)}
	w := &Watcher{Rules: Builtin(), Cards: []Broker{fb}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Scan: func() ([]Proc, error) { return procs, nil }, holds: map[string]*hold{}}
	w.Rules = compiled(t, w.Rules...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t0 := time.Now()

	w.Tick(ctx, t0)
	select {
	case <-fb.held:
	case <-time.After(time.Second):
		t.Fatal("no hold requested")
	}
	if r := fb.asked[0]; r.Priority != broker.Hold || !r.Pinned || r.Engine != "claim:steam-game" {
		t.Fatalf("request = %+v", r)
	}
	if len(fb.tracked) != 3 || fb.tracked[30] != "steam-game" || fb.tracked[40] != "steam-game" || fb.tracked[50] != "blender" {
		t.Fatalf("tracked = %v", fb.tracked)
	}

	procs = steam[:3] // the game exits
	w.Tick(ctx, t0.Add(5*time.Second))
	if w.holds["steam-game"] == nil {
		t.Fatal("hold ended inside the linger")
	}
	w.Tick(ctx, t0.Add(DefaultLinger+time.Second))
	if w.holds["steam-game"] != nil {
		t.Fatal("hold outlived the linger")
	}
	if got := strings.Join(fb.events, ","); got != "claim.started,claim.ended" {
		t.Fatalf("events = %s", got)
	}
	if len(fb.asked) != 1 {
		t.Fatalf("hold requested %d times", len(fb.asked))
	}
}

// A game holds every card on the node: the process table cannot say which
// card it will draw on. Every card learns the claims, and the machine's one
// event log hears the hold start and end once.
func TestWatcherHoldsEveryCard(t *testing.T) {
	procs := steam
	gpu0 := &fakeBroker{held: make(chan struct{}, 4)}
	gpu1 := &fakeBroker{held: make(chan struct{}, 4)}
	w := &Watcher{Rules: Builtin(), Cards: []Broker{gpu0, gpu1}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Scan: func() ([]Proc, error) { return procs, nil }, holds: map[string]*hold{}}
	w.Rules = compiled(t, w.Rules...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t0 := time.Now()

	w.Tick(ctx, t0)
	for i, fb := range []*fakeBroker{gpu0, gpu1} {
		select {
		case <-fb.held:
		case <-time.After(time.Second):
			t.Fatalf("gpu%d: no hold requested", i)
		}
		fb.mu.Lock()
		if len(fb.asked) != 1 || fb.asked[0].Engine != "claim:steam-game" || fb.tracked[50] != "blender" || len(fb.states) == 0 {
			t.Errorf("gpu%d: asked %+v, tracked %v, %d claim states", i, fb.asked, fb.tracked, len(fb.states))
		}
		fb.mu.Unlock()
	}

	procs = steam[:3]
	w.Tick(ctx, t0.Add(DefaultLinger+time.Second))
	if got := strings.Join(gpu0.events, ","); got != "claim.started,claim.ended" {
		t.Errorf("gpu0 events = %s", got)
	}
	if len(gpu1.events) != 0 {
		t.Errorf("gpu1 events = %v, want none: the node has one event log", gpu1.events)
	}
}

// A hold whose rule names gpu1 asks gpu1 alone, and only gpu1 reports the
// claim active; a rule without cards still holds every card.
func TestWatcherHoldsTheCardsItNames(t *testing.T) {
	cards := []*fakeBroker{{held: make(chan struct{}, 4)}, {held: make(chan struct{}, 4)}, {held: make(chan struct{}, 4)}}
	w := &Watcher{Cards: []Broker{cards[0], cards[1], cards[2]}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Scan: func() ([]Proc, error) { return steam, nil }, holds: map[string]*hold{}}
	w.Rules = compiled(t,
		Rule{Name: "elden", Exe: []string{"eldenring.exe"}, GPU: "gpu1", Cards: []int{1}},
		Rule{Name: "trainer", Exe: []string{"python3"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w.Tick(ctx, time.Now())
	asked := func(i int) []string {
		var out []string
		for range 2 {
			select {
			case <-cards[i].held:
			case <-time.After(200 * time.Millisecond):
			}
		}
		cards[i].mu.Lock()
		defer cards[i].mu.Unlock()
		for _, r := range cards[i].asked {
			out = append(out, r.Engine)
		}
		slices.Sort(out)
		return out
	}
	for i, want := range []string{"claim:trainer", "claim:elden,claim:trainer", "claim:trainer"} {
		if got := strings.Join(asked(i), ","); got != want {
			t.Errorf("gpu%d asked for %s, want %s", i, got, want)
		}
		cards[i].mu.Lock()
		if elden := cards[i].states[0]; elden.Name != "elden" || elden.Active != (i == 1) {
			t.Errorf("gpu%d reports %+v, want elden active only on gpu1", i, elden)
		}
		if trainer := cards[i].states[1]; !trainer.Active {
			t.Errorf("gpu%d reports %+v, want trainer active", i, trainer)
		}
		cards[i].mu.Unlock()
	}
}

// Windows-shaped process tables: Name is the exe, Cmdline the image path.
func TestBuiltinWindows(t *testing.T) {
	ps := []Proc{
		{PID: 4, Name: "System"},
		{PID: 100, Name: "steam.exe", Cmdline: `C:\Program Files (x86)\Steam\steam.exe`},
		{PID: 110, Name: "steamwebhelper.exe", Parent: 100, Cmdline: `C:\Program Files (x86)\Steam\bin\cef\steamwebhelper.exe`},
		{PID: 120, Name: "Cyberpunk2077.exe", Parent: 100, Cmdline: `D:\SteamLibrary\steamapps\common\Cyberpunk 2077\bin\x64\Cyberpunk2077.exe`},
		{PID: 130, Name: "wallpaper64.exe", Parent: 100, Cmdline: `C:\Program Files (x86)\Steam\steamapps\common\wallpaper_engine\wallpaper64.exe`},
		{PID: 200, Name: "EpicGamesLauncher.exe", Cmdline: `C:\Program Files (x86)\Epic Games\Launcher\Portal\Binaries\Win64\EpicGamesLauncher.exe`},
		// Epic Online Services runs from the tray with no game: its overlay and helper
		// sit under "Epic Online Services", with spaces (#81).
		{PID: 220, Name: "EOSOverlayRenderer-Win64-Shipping.exe", Cmdline: `C:\Program Files (x86)\Epic Games\Epic Online Services\managedArtifacts\98bc04bc842e4906993fd6d6644ffb8d\EOSOverlayRenderer-Win64-Shipping.exe`},
		{PID: 230, Name: "EpicOnlineServicesUserHelper.exe", Cmdline: `C:\Program Files (x86)\Epic Games\Epic Online Services\EpicOnlineServicesUserHelper.exe`},
		{PID: 210, Name: "FortniteClient-Win64-Shipping.exe", Parent: 200, Cmdline: `C:\Program Files\Epic Games\Fortnite\FortniteGame\Binaries\Win64\FortniteClient-Win64-Shipping.exe`},
		{PID: 300, Name: "Battle.net.exe", Cmdline: `C:\Program Files (x86)\Battle.net\Battle.net.exe`},
		{PID: 310, Name: "Agent.exe", Parent: 300, Cmdline: `C:\ProgramData\Battle.net\Agent\Agent.9001\Agent.exe`},
		{PID: 320, Name: "Overwatch.exe", Parent: 300, Cmdline: `C:\Program Files (x86)\Overwatch\_retail_\Overwatch.exe`},
		{PID: 400, Name: "blender.exe", Cmdline: `C:\Program Files\Blender Foundation\Blender 4.5\blender.exe`},
		{PID: 410, Name: "obs64.exe", Cmdline: `C:\Program Files\obs-studio\bin\64bit\obs64.exe`},
	}
	m := Match(compiled(t, Builtin()...), ps)
	want := map[string][]int{
		"steam-library":  {120},
		"epic-game":      {210},
		"battlenet-game": {320},
		"blender":        {400},
		"obs":            {410},
	}
	for name, pids := range want {
		got := m[name]
		if len(got) != len(pids) || (len(got) > 0 && got[0].PID != pids[0]) {
			t.Errorf("%s = %v, want %v", name, got, pids)
		}
	}
	if len(m) != len(want) {
		t.Errorf("unexpected matches: %v", m)
	}
}

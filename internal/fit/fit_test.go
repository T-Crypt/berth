// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package fit

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/contract"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/swapcost"
)

// recorded is a status berthd answered on aphotic on 2026-11-13, with a
// training lease holding the card pinned. Footprints of jobs Fit never ranks
// were cut and the training's name generalised; nothing else was changed.
func recorded(t *testing.T) *proto.Status {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "aphotic-training-pinned.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st proto.Status
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return &st
}

func engines(names ...string) []*config.Engine {
	out := make([]*config.Engine, len(names))
	for i, n := range names {
		out[i] = &config.Engine{Name: n}
	}
	return out
}

type got struct {
	Engine string
	Path   Path
	Why    string
	Tier   swapcost.Tier
	Start  contract.Duration
}

func summary(cs []Candidate) []got {
	out := make([]got, len(cs))
	for i, c := range cs {
		out[i] = got{c.Engine, c.Path, c.Why, c.Tier, c.Start}
	}
	return out
}

func check(t *testing.T, cs []Candidate, want []got) {
	t.Helper()
	g := summary(cs)
	if len(g) != len(want) {
		t.Fatalf("candidates = %+v, want %+v", g, want)
	}
	for i := range want {
		if g[i] != want[i] {
			t.Errorf("candidate %d = %+v\nwant          %+v", i, g[i], want[i])
		}
	}
}

var unknownCold = contract.Duration{Source: contract.Unknown, Why: "no switch measured"}

// The recorded training holds the card pinned: every engine waits for it,
// no start is estimated, and the reason names the holder.
func TestRankRecordedTraining(t *testing.T) {
	blocked := contract.Duration{Source: contract.Unknown, Why: "the card is out of reach"}
	check(t, Rank(recorded(t), engines("strata", "comfyui"), nil), []got{
		{"strata", Blocked, "training holds the card", swapcost.Cold, blocked},
		{"comfyui", Blocked, "training holds the card", swapcost.Cold, blocked},
	})
}

// A model split across two cards needs both, even when the node still
// serves on one of them. Prefer a copy on an unrelated free card.
func TestRankSplitEngineNeedsEveryCard(t *testing.T) {
	st := &proto.Status{GPUs: []proto.GPU{
		{Card: "gpu0", Scheduled: true},
		{Card: "gpu1", Scheduled: true, Passthrough: &proto.Passthrough{State: proto.CardPassthrough}},
		{Card: "gpu2", Scheduled: true},
	}}
	entries := []*config.Engine{{Name: "split", GPU: "gpu0,gpu1"}, {Name: "spare", GPU: "gpu2"}}
	blocked := contract.Duration{Source: contract.Unknown, Why: "the card is out of reach"}
	check(t, Rank(st, entries, nil), []got{
		{"spare", Free, "the card is free", swapcost.Cold, unknownCold},
		{"split", Blocked, "the card is passed through to a VM", swapcost.Cold, blocked},
	})
}

// Both cards are free. The node reports the first replica outside its
// configured hours, so only the second one can start now.
func TestRankUsesTheNodesClockForColdStarts(t *testing.T) {
	night := &config.Engine{Name: "night", GPU: "gpu0", Start: []string{"llama-server"}, Window: proto.Window{Start: 23 * 60, End: 7 * 60}}
	day := &config.Engine{Name: "day", GPU: "gpu1", Start: []string{"llama-server"}}
	replicas := []*config.Engine{night, day}
	st := &proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Scheduled: true}}}
	at := time.Date(2026, 11, 1, 22, 59, 59, 0, time.UTC)
	st.Schedules = []proto.Schedule{proto.ScheduleAt(night.Name, night.Window, at)}
	ranked := Rank(st, replicas, nil)
	if ranked[0].Entry != day || ranked[1].Path != Blocked || ranked[1].Why != "outside the engine's 23:00-07:00 window" || ranked[1].Start.Source != contract.Unknown {
		t.Errorf("outside hours: picked %s, second path %s", ranked[0].Engine, ranked[1].Path)
	}
	st.Schedules[0] = proto.ScheduleAt(night.Name, night.Window, at.Add(time.Second))
	if got := Rank(st, replicas, nil)[0]; got.Entry != night || got.Path != Free {
		t.Errorf("at opening: %+v", got)
	}
	st.Schedules = nil
	if got := Rank(st, replicas, nil)[0]; got.Entry != night {
		t.Errorf("without the node's reading: %+v", got)
	}
}

// Paths rank running, resume, free, drain, blocked; engines on one path keep
// berth.toml's order. Starts come from the switch book by tier, unknown
// where it has no samples.
func TestRankOrdersByPath(t *testing.T) {
	st := recorded(t)
	st.Leases = nil
	book, err := swapcost.NewBook(filepath.Join(t.TempDir(), "swapcost.json"))
	if err != nil {
		t.Fatal(err)
	}
	book.Record(swapcost.Sample{Engine: "comfyui", Tier: swapcost.Cold, Took: 8 * time.Second, At: time.Now()})
	book.Record(swapcost.Sample{Engine: "strata", Tier: swapcost.Warm, Took: 4 * time.Second, At: time.Now()})

	check(t, Rank(st, engines("comfyui", "acestep"), book), []got{
		{"comfyui", Free, "the card is free", swapcost.Cold, contract.Duration{Seconds: 8, Source: contract.Measured}},
		{"acestep", Free, "the card is free", swapcost.Cold, unknownCold},
	})

	st.Leases = []proto.Lease{
		{Engine: "strata", State: "parked"},
		{Engine: "dirk", Group: "llama-swap", State: "active"},
	}
	check(t, Rank(st, engines("comfyui", "strata"), book), []got{
		{"strata", Resume, "parked in RAM", swapcost.Warm, contract.Duration{Seconds: 4, Source: contract.Measured}},
		{"comfyui", Drain, "drains strata and llama-swap (dirk)", swapcost.Cold, contract.Duration{Seconds: 8, Source: contract.Measured}},
	})

	// The model that holds the card, and the router whose model holds it,
	// are already there: no drain of themselves, no switch.
	hot := contract.Duration{Source: contract.Default, Why: "already on the card, no switch"}
	check(t, Rank(st, engines("comfyui", "dirk", "llama-swap"), book), []got{
		{"dirk", Running, "already on the card", swapcost.Hot, hot},
		{"llama-swap", Running, "already on the card", swapcost.Hot, hot},
		{"comfyui", Drain, "drains strata and llama-swap (dirk)", swapcost.Cold, contract.Duration{Seconds: 8, Source: contract.Measured}},
	})
}

// The weights are still warm, but a parked engine cannot wake on a
// pinned card. Prefer the spare until the game lets go.
func TestRankParkedEngineOnPinnedCard(t *testing.T) {
	st := &proto.Status{
		GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Scheduled: true}},
		Leases: []proto.Lease{
			{Card: "gpu0", Engine: "chat", State: "parked"},
			{Card: "gpu0", Engine: "game", State: "active", Pinned: true},
		},
	}
	es := engines("chat", "spare")
	es[0].GPU, es[1].GPU = "gpu0", "gpu1"
	blocked := contract.Duration{Source: contract.Unknown, Why: "the card is out of reach"}
	check(t, Rank(st, es, nil), []got{
		{"spare", Free, "the card is free", swapcost.Cold, unknownCold},
		{"chat", Blocked, "game holds the card", swapcost.Warm, blocked},
	})
	st.Leases = st.Leases[:1]
	check(t, Rank(st, es, nil), []got{
		{"chat", Resume, "parked in RAM", swapcost.Warm, unknownCold},
		{"spare", Free, "the card is free", swapcost.Cold, unknownCold},
	})
}

type idleCard int

func (c idleCard) Read(context.Context) (gpu.Snapshot, error) {
	return gpu.Snapshot{Index: int(c), Total: 24 << 30, Free: 24 << 30}, nil
}

// A down booking leaves the GPU empty, but a request for it would wait.
// A saved status must keep the same answer once the booking is removed.
func TestRankSkipsScheduledDowntime(t *testing.T) {
	events, ids, seq, ledger := node.Shared()
	var cards []*node.Card
	for i, name := range []string{"gpu0", "gpu1"} {
		b := broker.New(broker.Config{Card: name, Events: events, IDs: ids, Seq: seq, Ledger: ledger}, idleCard(i), procs.Map{})
		b.Tick(t.Context())
		cards = append(cards, &node.Card{Name: name, B: b})
	}
	n, err := node.New(events, ids, cards...)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	n.SetBookings([]proto.Booking{{ID: "b1", Kind: proto.BookDown, Card: "gpu0", Who: "operator",
		Start: now.Add(-time.Hour), End: now.Add(time.Hour)}})
	saved := n.Status()
	n.SetBookings(nil)
	current := n.Status()

	es := engines("both", "left", "right")
	es[0].GPU, es[1].GPU, es[2].GPU = "gpu1,gpu0", "gpu0", "gpu1"
	if c := Rank(&saved, es, nil); c[0].Engine != "right" || c[0].Path != Free || c[1].Path != Blocked || c[2].Path != Blocked {
		t.Errorf("rank during downtime = %+v", summary(c))
	}
	if CardFree(node.View(&saved, "gpu0")) {
		t.Error("background work would start during downtime")
	}
	saved.Leases = []proto.Lease{{Engine: "left", Card: "gpu0", State: "parked"}}
	if c := Rank(&saved, es[1:], nil); c[0].Engine != "right" || c[1].Path != Blocked || c[1].Tier != swapcost.Warm {
		t.Errorf("parked during downtime = %+v", summary(c))
	}
	if !CardFree(node.View(&current, "gpu0")) || Rank(&current, es, nil)[0].Engine != "both" {
		t.Error("cancelled downtime still blocks the card")
	}
}

// The card is free only when nothing holds, uses or waits for it and it
// serves this machine.
func TestCardFree(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   *proto.Status
		want bool
	}{
		{"no reading", nil, false},
		{"empty card", &proto.Status{}, true},
		{"a lease", &proto.Status{Leases: []proto.Lease{{Engine: "chat"}}}, false},
		{"a waiter", &proto.Status{Waiting: []proto.Lease{{Engine: "chat"}}}, false},
		{"a stowaway", &proto.Status{Squatters: []proto.Squatter{{PID: 7}}}, false},
		{"claim rules, none matching", &proto.Status{Claims: []proto.Claim{{Name: "steam-game"}, {Name: "blender"}}}, true},
		{"a tracked app running", &proto.Status{Claims: []proto.Claim{{Name: "steam-game"}, {Name: "blender", Active: true}}}, false},
		{"in a VM", &proto.Status{Passthrough: &proto.Passthrough{State: proto.CardPassthrough}}, false},
		{"probe failing", &proto.Status{ProbeErr: "nvidia-smi: exit 9"}, false},
		{"cordoned", &proto.Status{GPUs: []proto.GPU{{Scheduled: true, Cordoned: true}}}, false},
	} {
		if got := CardFree(tc.st); got != tc.want {
			t.Errorf("%s: CardFree = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The card is out of reach while it is in a VM, cordoned, or a pinned lease
// has it; an ordinary holder is drained the usual way.
func TestOutOfReach(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   *proto.Status
		want string
	}{
		{"no reading", nil, ""},
		{"free card", &proto.Status{}, ""},
		{"an ordinary holder", &proto.Status{Leases: []proto.Lease{{Engine: "llama-swap"}}}, ""},
		{"a game", &proto.Status{Leases: []proto.Lease{{Engine: "claim:steam-game", Pinned: true}}}, "claim:steam-game holds the card"},
		{"in a VM", &proto.Status{Passthrough: &proto.Passthrough{State: proto.CardPassthrough}}, "the card is passed through to a VM"},
		{"cordoned", &proto.Status{GPUs: []proto.GPU{{Scheduled: true, Cordoned: true}}}, "the card is cordoned"},
	} {
		if got := OutOfReach(tc.st); got != tc.want {
			t.Errorf("%s: OutOfReach = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Both cards are free. Only one engine can start when the node reports
// both down. An engine that comes back into service keeps its place.
func TestRankSkipsAnOfflineEngineWithoutAStart(t *testing.T) {
	first := &config.Engine{Name: "external", GPU: "gpu0", URL: "http://127.0.0.1:8080"}
	second := &config.Engine{Name: "managed", GPU: "gpu1", URL: "http://127.0.0.1:8081", Start: []string{"llama-server"}}
	candidates := []*config.Engine{first, second}
	st := &proto.Status{
		GPUs:    []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Scheduled: true}},
		Engines: []proto.Engine{{Name: first.Name, URL: first.URL, State: "down"}, {Name: second.Name, URL: second.URL, State: "down"}},
	}
	for _, state := range []string{"down", "latched"} {
		st.Engines[0].State = state
		cs := Rank(st, candidates, nil)
		if cs[0].Entry != second || cs[0].Path != Free ||
			cs[1].Entry != first || cs[1].Path != Blocked ||
			cs[1].Why != "the engine is down and has no start command" ||
			cs[1].Start.Source != contract.Unknown || cs[1].Start.Why != cs[1].Why {
			t.Errorf("%s: wrong offline ranking %+v", state, summary(cs))
		}
	}
	first.Start = []string{"llama-server"}
	if cs := Rank(st, candidates, nil); cs[0].Entry != first || cs[0].Path != Free {
		t.Fatalf("can start either engine: %+v", summary(cs))
	}
	first.Start = nil
	st.Engines[0].State, st.Engines[0].Up = "up", true
	if cs := Rank(st, candidates, nil); cs[0].Entry != first || cs[0].Path != Free {
		t.Fatalf("first engine is back: %+v", summary(cs))
	}
	st.Engines = nil
	if cs := Rank(st, candidates, nil); cs[0].Entry != first || cs[0].Path != Free {
		t.Fatalf("no engine reading: %+v", summary(cs))
	}
}

// A card can have free memory and no probe error yet be waiting for a
// fresh reading. Only engines needing that card should wait with it.
func TestRankWaitsForFreshObservation(t *testing.T) {
	var st proto.Status
	err := json.Unmarshal([]byte(`{"gpus":[
		{"card":"gpu0","scheduled":true},
		{"card":"gpu1","scheduled":true,"observation_wait":"waiting for a fresh GPU observation"},
		{"card":"gpu2","scheduled":true}
	]}`), &st)
	if err != nil {
		t.Fatal(err)
	}
	es := engines("split", "spare")
	es[0].GPU, es[1].GPU = "gpu0,gpu1", "gpu2"
	cs := Rank(&st, es, nil)
	if cs[0].Engine != "spare" || cs[0].Path != Free || cs[1].Path != Blocked ||
		cs[1].Why != "waiting for a fresh GPU observation" || cs[1].Start.Source != contract.Unknown {
		t.Fatalf("rank while waiting: %+v", summary(cs))
	}
	st.Leases = []proto.Lease{{Card: "gpu2", Engine: "other"}}
	if got := Rank(&st, es, nil); got[0].Engine != "spare" || got[0].Path != Drain {
		t.Fatalf("rank with a drainable alternative: %+v", summary(got))
	}
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package fit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/contract"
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

// A whole-card start can drain only the third replica's holder.
// The first needs both GPUs, including the one with a foreground job.
func TestRankWholeCardDrain(t *testing.T) {
	engines := []*config.Engine{
		{Name: "split", GPU: "gpu0,gpu1", Start: []string{"serve"}},
		{Name: "next", GPU: "gpu2", Start: []string{"serve"}},
		{Name: "spare", GPU: "gpu3", Start: []string{"serve"}},
	}
	st := &proto.Status{Leases: []proto.Lease{
		{Card: "gpu1", Engine: "render", State: "active", Needs: 1 << 30, Priority: "foreground"},
		{Card: "gpu2", Engine: "indexer", State: "active", Needs: 1 << 30, Priority: "batch", TurnS: 60},
		{Card: "gpu3", Engine: "tagger", State: "active", Needs: 1 << 30, Priority: "batch"},
	}}
	for _, card := range []string{"gpu0", "gpu1", "gpu2", "gpu3"} {
		free := uint64(7 << 30)
		if card == "gpu0" {
			free = 8 << 30
		}
		st.GPUs = append(st.GPUs, proto.GPU{Card: card, Scheduled: true, Total: 8 << 30, Free: free})
	}
	got := Rank(st, engines, nil)
	if got[0].Engine != "spare" || got[0].Path != Drain || got[1].Path != Blocked || got[2].Path != Blocked {
		t.Errorf("whole card: picked %s, paths %s/%s/%s", got[0].Engine, got[0].Path, got[1].Path, got[2].Path)
	}
	st.Leases[1].TurnS = 0
	if first := Rank(st, engines, nil)[0]; first.Engine != "next" {
		t.Errorf("after the turn: picked %s", first.Engine)
	}
	engines[0].NeedsMiB = config.MiBs{1024, 1024}
	if first := Rank(st, engines, nil)[0]; first.Engine != "split" {
		t.Errorf("a small model can share: picked %s", first.Engine)
	}
}

// A background replica that leaves its priority unset runs at batch.
// It cannot drain an interactive holder even for an ordinary chat.
func TestRankUsesBackgroundPriority(t *testing.T) {
	engines := []*config.Engine{
		{Name: "first", GPU: "gpu0", Background: true, Start: []string{"serve"}},
		{Name: "other", GPU: "gpu1", Background: true, Start: []string{"serve"}},
	}
	st := &proto.Status{
		GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Scheduled: true}},
		Leases: []proto.Lease{
			{Card: "gpu0", Engine: "chat", State: "active", Priority: "interactive"},
			{Card: "gpu1", Engine: "tagger", State: "active", Priority: "batch"},
		},
	}
	got := Rank(st, engines, nil)
	if got[0].Engine != "other" || got[1].Path != Blocked {
		t.Errorf("implicit batch: picked %s, second path %s", got[0].Engine, got[1].Path)
	}
	engines[0].Background = false
	if first := Rank(st, engines, nil)[0]; first.Engine != "first" {
		t.Errorf("implicit interactive: picked %s", first.Engine)
	}
}

// Paths rank running, resume, free, share, drain, blocked; ties keep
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

func TestRankSharesInCardOrder(t *testing.T) {
	st := &proto.Status{
		GPUs: []proto.GPU{
			{Card: "gpu0", Scheduled: true, Shareable: 2 << 30},
			{Card: "gpu1", Scheduled: true, Shareable: 6 << 30},
		},
		Leases: []proto.Lease{{Card: "gpu1", Engine: "render", State: "active", Pinned: true}},
	}
	e := &config.Engine{Name: "split", GPU: "gpu1,gpu0", NeedsMiB: config.MiBs{6144, 2048}}
	path := func() Path { return Rank(st, []*config.Engine{e}, nil)[0].Path }
	if got := path(); got != Share {
		t.Fatalf("fits on both cards: %s", got)
	}
	st.GPUs[0].Shareable--
	if got := path(); got != Blocked {
		t.Fatalf("one byte short on the second card: %s", got)
	}
}

// The 4 GiB share fits beside a pinned render on gpu1. Only the 2 GiB
// share needs a drain, on gpu0. The config lists gpu1 first.
func TestRankDrainsOnlyTheShortCard(t *testing.T) {
	st := &proto.Status{
		GPUs: []proto.GPU{
			{Card: "gpu0", Scheduled: true, Total: 24 << 30, Shareable: 1 << 30},
			{Card: "gpu1", Scheduled: true, Total: 24 << 30, Shareable: 4 << 30},
		},
		Leases: []proto.Lease{
			{Card: "gpu0", Engine: "embed", State: "active", Needs: 23 << 30, DrainBytes: 23 << 30, Priority: "batch"},
			{Card: "gpu1", Engine: "render", State: "active", Needs: 20 << 30, Pinned: true},
		},
	}
	e := &config.Engine{Name: "split", GPU: "gpu1,gpu0", NeedsMiB: config.MiBs{4096, 2048}}
	rank := func() Candidate { return Rank(st, []*config.Engine{e}, nil)[0] }
	if got := rank(); got.Path != Drain || got.Why != "drains embed" {
		t.Errorf("got %s (%s), want only embed drained", got.Path, got.Why)
	}
	st.Leases[0].TurnS = 15
	if got := rank(); got.Path != Blocked {
		t.Errorf("minimum turn: %s", got.Path)
	}
	st.Leases[0].TurnS = 0
	e.Background = true
	st.Leases[0].Priority = "interactive"
	if got := rank(); got.Path != Blocked {
		t.Errorf("background model would interrupt an interactive lease: %s", got.Path)
	}
	e.Background = false
	st.Leases[0].Priority = "batch"
	st.GPUs[1].Shareable--
	if got := rank(); got.Path != Blocked || got.Why != "render holds the card" {
		t.Errorf("one byte short beside render: %s (%s)", got.Path, got.Why)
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

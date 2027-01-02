// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package fit

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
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

type occupiedCard gpu.Snapshot

func (c *occupiedCard) Read(context.Context) (gpu.Snapshot, error) { return gpu.Snapshot(*c), nil }

// Both cards have unleased work. Only the second has enough free
// memory for a whole-card start. With room on both, entry order wins.
func TestRankAvoidsAFullUnleasedCard(t *testing.T) {
	events, ids, seq, ledger := node.Shared()
	var cards []*node.Card
	var probes [2]occupiedCard
	read := func(i int, free uint64) {
		used := 24<<30 - free
		probes[i] = occupiedCard{Index: i, Total: 24 << 30, Used: used, Free: free, At: time.Now(),
			Procs: []gpu.Proc{{PID: 101 + i, Name: "other", Used: used}}}
		cards[i].B.Tick(t.Context())
	}
	for i, name := range []string{"gpu0", "gpu1"} {
		b := broker.New(broker.Config{Card: name, Events: events, IDs: ids, Seq: seq, Ledger: ledger,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, &probes[i], procs.Map{})
		cards = append(cards, &node.Card{Name: name, B: b})
	}
	n, err := node.New(events, ids, cards...)
	if err != nil {
		t.Fatal(err)
	}
	read(0, 256*gpu.MiB)
	read(1, 512*gpu.MiB)
	es := engines("first", "spare")
	es[0].GPU, es[1].GPU = "gpu0", "gpu1"
	st := n.Status()
	if got := Rank(&st, es, nil); got[0].Engine != "spare" || got[1].Path != Blocked {
		t.Fatalf("whole-card pick %s, paths %s and %s", got[0].Engine, got[0].Path, got[1].Path)
	}

	es[0].NeedsMiB = config.MiBs{128}
	if got := Rank(&st, es, nil); got[0].Engine != "first" {
		t.Fatalf("sized pick %s", got[0].Engine)
	}
	es[0].GPU = "gpu1,gpu0"
	es[0].NeedsMiB = config.MiBs{128, 0}
	if got := Rank(&st, es[:1], nil); got[0].Path != Blocked {
		t.Fatalf("whole second share got %s", got[0].Path)
	}
	es[0].NeedsMiB = config.MiBs{0, 128}
	if got := Rank(&st, es[:1], nil); got[0].Path == Blocked {
		t.Fatal("the second share asks for only 128 MiB")
	}
	es[0].GPU = "gpu0"
	es[0].NeedsMiB = nil
	read(0, 512*gpu.MiB)
	st = n.Status()
	if got := Rank(&st, es, nil); got[0].Engine != "first" {
		t.Fatalf("pick after release %s", got[0].Engine)
	}
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/eventlog"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/server"
)

// twoCards is a berthd with two cards, gpu0 at 0000:01:00.0 and gpu1 at
// 0000:09:00.0, sharing one event log and lease counter as berthd's do.
func twoCards(t *testing.T) (string, *node.Node) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "berth.sock")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	events, ids := eventlog.New(), &atomic.Uint64{}
	var cards []*node.Card
	for _, c := range []struct{ name, addr string }{{"gpu0", "0000:01:00.0"}, {"gpu1", "0000:09:00.0"}} {
		b := broker.New(broker.Config{Card: c.name, Events: events, IDs: ids,
			Poll: 20 * time.Millisecond, DefaultWait: 10 * time.Second, Log: log}, emptyCard{}, procs.System{})
		go b.Run(ctx)
		cards = append(cards, &node.Card{Name: c.name, Addr: c.addr, B: b})
	}
	n, err := node.New(events, ids, cards...)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(ctx, ln, n, server.Extras{}, log) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, c := range cards {
			if l, err := c.B.Acquire(ctx, broker.Request{Engine: "test-cleanup", Priority: broker.Hold, Pinned: true, Wait: 10 * time.Second}, nil); err == nil {
				l.Release()
			}
		}
	})
	return sock, n
}

// The same engine previously took 8 GiB on gpu0 and 3.5 GiB on gpu1.
// The node's table keeps the first peak, but only gpu1 has the right
// measurement to start it beside a pinned job with 4 GiB left.
func TestResolveUsesTheCardsOwnPeak(t *testing.T) {
	events, ids, seq, ledger := node.Shared()
	var cards []*node.Card
	for i, name := range []string{"gpu0", "gpu1"} {
		d := &wakeCard{total: 24 << 30}
		b := broker.New(broker.Config{Card: name, Events: events, IDs: ids, Seq: seq, Ledger: ledger, Log: slogDiscard()}, d, procs.Map{101: 100})
		b.Tick(t.Context())
		hold := func(engine string, needs uint64) *broker.Lease {
			t.Helper()
			l, err := b.Acquire(t.Context(), broker.Request{Engine: engine, Priority: broker.Foreground, Pinned: true, Needs: needs, Wait: time.Second}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return l
		}
		previous := hold("second", 0)
		previous.Attach(100)
		d.set(gpu.Proc{PID: 101, Used: []uint64{8 << 30, 3584 << 20}[i]})
		b.Tick(t.Context())
		previous.Release()
		d.set()
		b.Tick(t.Context())
		defer hold("render", 20<<30).Release()
		cards = append(cards, &node.Card{Name: name, B: b})
	}
	n, err := node.New(events, ids, cards...)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{Socket: statusDaemon(t, n.Status()), Engines: []config.Engine{
		{Name: "first", GPU: "gpu0", Serves: []string{"qwen"}, LearnSize: true},
		{Name: "second", GPU: "gpu1", Serves: []string{"qwen"}, LearnSize: true},
	}}
	got, ok := g.resolve(t.Context(), "qwen", "")
	if !ok || got.engine == nil {
		t.Fatal("missing model")
	}
	if got.engine.Name != "second" {
		t.Errorf("picked %s, only second fits its card's measured size", got.engine.Name)
	}
}

// A background engine on gpu1, named by its PCI address, starts while a
// hold has gpu0, and the board puts each holder under its own card.
func TestBackgroundEngineStartsOnItsCardWhileAnotherIsHeld(t *testing.T) {
	sock, n := twoCards(t)
	hold, err := n.Cards()[0].B.Acquire(context.Background(), broker.Request{Engine: "game", Priority: broker.Hold, Pinned: true, Wait: time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	addr := freeAddr(t)
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Engines: []config.Engine{{Name: "tagger", Type: "llamacpp", URL: "http://" + addr, GPU: "0000:09:00.0",
			Start:      []string{"env", "BERTH_GW_ENGINE=" + addr + ",tagger-model", os.Args[0]},
			Background: true, IdleAfter: config.Duration{Duration: 100 * time.Millisecond}}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.Background(ctx, 50*time.Millisecond)

	until(t, "the tagger to start on gpu1 beside the hold on gpu0", func() bool {
		ls := n.Cards()[1].B.Status().Leases
		return len(ls) == 1 && ls[0].Engine == "tagger" && ls[0].State == "active"
	})
	holders := map[string][]string{}
	st := n.Status()
	for _, c := range boardOf("box", &st, nil, nil, nil, nil).Cards {
		for _, h := range c.Holders {
			holders[c.Card] = append(holders[c.Card], h.Name)
		}
	}
	if len(holders) != 2 || len(holders["gpu0"]) != 1 || holders["gpu0"][0] != "game" ||
		len(holders["gpu1"]) != 1 || holders["gpu1"][0] != "tagger" {
		t.Errorf("board holders = %v, want game on gpu0 and tagger on gpu1", holders)
	}
}

// A pinned run cannot be drained, but a sized model may share its card.
// Each card has 24 GiB. Only the second has 4 GiB left.
func TestResolveBesideAPinnedRun(t *testing.T) {
	sock, n := twoCards(t)
	for i, card := range n.Cards() {
		held, err := card.B.Acquire(t.Context(), broker.Request{Engine: "render", Priority: broker.Foreground, Pinned: true,
			Needs: []uint64{21 << 30, 20 << 30}[i], Wait: time.Second}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()
	}
	g := &Gateway{Socket: sock, Engines: []config.Engine{
		{Name: "first", GPU: "gpu0", Serves: []string{"qwen"}, NeedsMiB: config.MiBs{4096}},
		{Name: "second", GPU: "0000:09:00.0", Serves: []string{"qwen"}, NeedsMiB: config.MiBs{4096}},
	}}
	got, ok := g.resolve(t.Context(), "qwen", "")
	if !ok || got.engine == nil {
		t.Fatal("missing model")
	}
	if got.engine.Name != "second" {
		t.Errorf("picked %s, only second can share", got.engine.Name)
	}
}

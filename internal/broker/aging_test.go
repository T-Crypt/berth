// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/swapcost"
)

// queueOrder is the engines in the queue, head first.
func agedQueueOrder(b *Broker) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.queue))
	for i, w := range b.queue {
		out[i] = w.engine
	}
	return out
}

func promoted(evs []proto.Event) []proto.Event {
	var out []proto.Event
	for _, e := range evs {
		if e.Kind == proto.EvPromoted {
			out = append(out, e)
		}
	}
	return out
}

// A batch waiter behind an equal-priority holder keeps its place until it
// ages; at the limit it ranks as interactive, ahead of a later interactive
// waiter, and the event says so once.
func TestBatchWaiterAgesPastTheLimit(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive, MinTurn: time.Hour}))

	batch := acquireW(b, Request{Engine: "pocket", Priority: Batch})
	firstReason(t, batch)

	clk.set(turnBase.Add(time.Minute))
	b.Tick(context.Background())

	chat := acquireW(b, Request{Engine: "chat", Priority: Interactive})
	firstReason(t, chat)

	if got := agedQueueOrder(b); len(got) != 2 || got[0] != "chat" || got[1] != "pocket" {
		t.Fatalf("queue before aging = %v, want chat then pocket", got)
	}

	// Just short of the limit: still batch, still behind the interactive.
	clk.set(turnBase.Add(9*time.Minute + 59*time.Second))
	b.Tick(context.Background())
	if got := agedQueueOrder(b); len(got) != 2 || got[0] != "chat" || got[1] != "pocket" {
		t.Fatalf("queue just before aging = %v, want chat then pocket", got)
	}
	if n := len(promoted(eventsOf(b))); n != 0 {
		t.Fatalf("promoted %d times before the limit, want 0", n)
	}

	// At the limit the older batch waiter ranks as interactive and goes
	// ahead of the later interactive waiter.
	clk.set(turnBase.Add(10 * time.Minute))
	b.Tick(context.Background())
	if got := agedQueueOrder(b); len(got) != 2 || got[0] != "pocket" || got[1] != "chat" {
		t.Fatalf("queue after aging = %v, want pocket then chat", got)
	}
	evs := promoted(eventsOf(b))
	if len(evs) != 1 {
		t.Fatalf("promoted %d times at the limit, want 1", len(evs))
	}
	if want := "batch waiter aged 10m0s; ranked as interactive"; evs[0].Detail != want {
		t.Fatalf("promote detail = %q, want %q", evs[0].Detail, want)
	}
	if evs[0].Engine != "pocket" {
		t.Fatalf("promote event names %q, want pocket", evs[0].Engine)
	}

	// It stays promoted and says so only once.
	clk.set(turnBase.Add(12 * time.Minute))
	b.Tick(context.Background())
	if n := len(promoted(eventsOf(b))); n != 1 {
		t.Fatalf("promoted %d times after a later tick, want 1", n)
	}
}

// An aged batch waiter ranks as interactive, not higher: it never drains a
// foreground holder.
func TestAgedBatchWaiterNeverDrainsForegroundHolder(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	holder := must(t, acquire(b, Request{Engine: "call", Priority: Foreground}))

	batch := acquireW(b, Request{Engine: "pocket", Priority: Batch})
	firstReason(t, batch)

	clk.set(turnBase.Add(11 * time.Minute))
	b.Tick(context.Background())

	b.mu.Lock()
	state := holder.l.state
	b.mu.Unlock()
	if state != active {
		t.Fatalf("foreground holder is %s, want active", state)
	}
	select {
	case d := <-holder.l.drainCh:
		t.Fatalf("aged batch waiter drained the foreground holder: %s", d)
	default:
	}
	if n := len(promoted(eventsOf(b))); n != 1 {
		t.Fatalf("promoted %d times, want 1", n)
	}
}

// The limit follows the swap book: four measured starts, when that is more
// than 10 minutes.
func TestAgedLimitFollowsMeasuredStart(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	book, err := swapcost.NewBook("")
	if err != nil {
		t.Fatal(err)
	}
	book.Record(swapcost.Sample{Engine: "pocket", Tier: swapcost.Cold, Took: 5 * time.Minute})
	b.cfg.SwapCost = book

	must(t, acquire(b, Request{Engine: "call", Priority: Foreground}))
	batch := acquireW(b, Request{Engine: "pocket", Priority: Batch})
	firstReason(t, batch)

	clk.set(turnBase.Add(19 * time.Minute))
	b.Tick(context.Background())
	if n := len(promoted(eventsOf(b))); n != 0 {
		t.Fatalf("promoted %d times before 4x the measured start, want 0", n)
	}

	clk.set(turnBase.Add(20 * time.Minute))
	b.Tick(context.Background())
	evs := promoted(eventsOf(b))
	if len(evs) != 1 || !strings.Contains(evs[0].Detail, "aged 20m0s") {
		t.Fatalf("promote events = %+v, want one aged 20m0s", evs)
	}
}

func eventsOf(b *Broker) []proto.Event {
	evs, _, _ := b.Events(0, false)
	return evs
}

// A fixed age_after sets the limit: the batch waiter ages there, not at 10
// minutes.
func TestAgeAfterFixedLimit(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	b.cfg.AgeAfter = 3 * time.Minute

	must(t, acquire(b, Request{Engine: "call", Priority: Foreground}))
	batch := acquireW(b, Request{Engine: "pocket", Priority: Batch})
	firstReason(t, batch)

	clk.set(turnBase.Add(3*time.Minute - time.Second))
	b.Tick(context.Background())
	if n := len(promoted(eventsOf(b))); n != 0 {
		t.Fatalf("promoted %d times before the fixed limit, want 0", n)
	}

	clk.set(turnBase.Add(3 * time.Minute))
	b.Tick(context.Background())
	evs := promoted(eventsOf(b))
	if len(evs) != 1 || !strings.Contains(evs[0].Detail, "aged 3m0s") {
		t.Fatalf("promote events = %+v, want one aged 3m0s", evs)
	}
}

// "0s" or a negative age_after turns aging off: a batch waiter never ranks
// as interactive, however long it waits.
func TestAgeAfterOff(t *testing.T) {
	for _, off := range []time.Duration{-time.Second, -time.Hour} {
		b, clk := startTurnBroker(t, procs.Map{})
		b.cfg.AgeAfter = off

		must(t, acquire(b, Request{Engine: "call", Priority: Foreground}))
		batch := acquireW(b, Request{Engine: "pocket", Priority: Batch})
		firstReason(t, batch)

		clk.set(turnBase.Add(time.Hour))
		b.Tick(context.Background())
		if n := len(promoted(eventsOf(b))); n != 0 {
			t.Fatalf("age_after %s: promoted %d times, want 0", off, n)
		}
	}
}

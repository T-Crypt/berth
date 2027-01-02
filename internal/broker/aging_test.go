// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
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

// Aging changes ordering only: an aged batch waiter still asks for a batch
// holder as a batch request, so the drain gets no preempt ceiling.
func TestAgedBatchWaiterGivesABatchHolderNoCeiling(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	b.cfg.PreemptAfter = 2 * time.Minute
	holder := must(t, acquire(b, Request{Engine: "comfyui", Priority: Batch, Needs: 20 * GiB, MinTurn: time.Minute}))

	batch := acquireW(b, Request{Engine: "pocket", Priority: Batch, Needs: 20 * GiB})
	firstReason(t, batch)

	// The minimum turn ends and the waiter ages in the same pass.
	clk.set(turnBase.Add(11 * time.Minute))
	b.Tick(context.Background())

	select {
	case d := <-holder.Drains():
		if d.MaxWait != 0 {
			t.Errorf("drain ceiling = %s, want none: the waiter's raw class is batch", d.MaxWait)
		}
	case <-time.After(time.Second):
		t.Fatal("the aged batch waiter did not drain the batch holder")
	}
}

// A booking or queue prio can move an aged batch waiter to foreground.
// A later pinned job must not take the space it needs, on one or more cards.
func TestReclassifiedWaiterKeepsItsPlace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		booking bool
		cards   int
	}{
		{"operator", false, 1}, {"booking", true, 1},
		{"operator-pair", false, 2}, {"booking-pair", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bs := node(t, "gpu0", "gpu1")[:tc.cards]
				clk := newMinClock(turnBase)
				for _, c := range bs {
					c.nowFn = clk.now
				}
				b := bs[0]
				pin := must(t, acquire(b, Request{Engine: "editor", Priority: Interactive, Needs: 12 * GiB, Pinned: true}))
				large := acquireW(b, Request{Engine: "large", Priority: Batch})
				firstReason(t, large)
				clk.set(turnBase.Add(11 * time.Minute))
				tickAll(bs)
				if len(promoted(eventsOf(b))) != 1 {
					t.Fatal("batch waiter did not age")
				}

				if tc.booking {
					b.SetBookings([]proto.Booking{book(b, "turn", proto.BookRun, "large", "", 0, time.Hour)})
				} else if _, err := b.Queue(waiterID(t, b, "large"), QueuePrio, "foreground"); err != nil {
					t.Fatal(err)
				}
				if row := leaseRow(t, b, "large"); row.Priority != "foreground" || row.Position != 1 {
					t.Fatalf("head = %s at %d, want foreground at 1", row.Priority, row.Position)
				}

				// The new job fits beside the editor, but the foreground
				// waiter now has the same protection as any other head.
				ls, err := AcquireAll(t.Context(), bs, nil, Request{Engine: "small", Priority: Batch, Pinned: true, Needs: 4 * GiB, Wait: time.Second}, nil)
				if err == nil {
					t.Error("later pinned job passed a foreground waiter")
					for _, l := range ls {
						l.Release()
					}
				} else if !strings.Contains(err.Error(), "gave up after 1s") {
					t.Errorf("small job: %v, want a queue timeout", err)
				}
				pin.Release()
				tickAll(bs)
				must(t, large.ch).Release()
			})
		})
	}
}

// An aged batch waiter that no drain can help keeps its reason, but a later
// waiter that fits beside the blocker is granted.
func TestAgedHeadWaiterDoesNotBlockASizedWaiter(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	must(t, acquire(b, Request{Engine: "game", Priority: Foreground, Needs: 12 * GiB}))

	batch := acquireW(b, Request{Engine: "pocket", Priority: Batch})
	firstReason(t, batch)

	clk.set(turnBase.Add(11 * time.Minute))
	b.Tick(context.Background())

	// The aged batch waiter wants the whole card and a foreground holder
	// blocks it; a 4 GiB interactive request fits beside that holder.
	chat := must(t, acquire(b, Request{Engine: "chat", Priority: Interactive, Needs: 4 * GiB}))
	if chat == nil {
		t.Fatal("the sized interactive waiter was not granted")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.queue) != 1 || b.queue[0].engine != "pocket" {
		names := make([]string, len(b.queue))
		for i, w := range b.queue {
			names[i] = w.engine
		}
		t.Fatalf("queue = %v, want the batch waiter still waiting", names)
	}
	if why := b.queue[0].lastWait; !strings.Contains(why, "held by") {
		t.Fatalf("batch waiter reason = %q, want the foreground holder named", why)
	}
}

// A sized request that fits behind a blocked aged waiter can take its
// share here and the rest on another card.
func TestAgedHeadWaiterDoesNotBlockSeveralCards(t *testing.T) {
	bs := node(t, "gpu0", "gpu1")
	clk := newMinClock(turnBase)
	for _, b := range bs {
		b.nowFn = clk.now
	}
	game := must(t, acquire(bs[0], Request{Engine: "game", Priority: Foreground, Needs: 12 * GiB}))
	batch := acquireW(bs[0], Request{Engine: "pocket", Priority: Batch})
	firstReason(t, batch)
	clk.set(turnBase.Add(11 * time.Minute))
	tickAll(bs)

	ls, err := AcquireAll(t.Context(), bs, nil, Request{Engine: "chat", Priority: Interactive, Needs: 4 * GiB, Wait: 2 * time.Second}, nil)
	if err != nil {
		t.Fatalf("sized lease beside game: %v", err)
	}
	releasePair(t, ls)
	game.Release()
	tickAll(bs)
	must(t, batch.ch)
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

// queueOrder is the queue as the status reports it, engine names in order.
func queueOrder(b *Broker) []string {
	var out []string
	for _, l := range b.Status().Waiting {
		out = append(out, l.Engine)
	}
	return out
}

func waiterID(t *testing.T, b *Broker, engine string) string {
	t.Helper()
	for _, l := range b.Status().Waiting {
		if l.Engine == engine {
			return l.ID
		}
	}
	t.Fatalf("no waiter %s in %v", engine, queueOrder(b))
	return ""
}

// An operator can see the first share before the second joins the
// queue. If only the first share changes place, two gangs can each
// head one queue and neither can take the two free cards.
func TestQueueChangeWhileJoiningCards(t *testing.T) {
	for _, action := range []QueueAction{QueueBump, QueuePrio} {
		t.Run(string(action), func(t *testing.T) {
			bs := node(t, "gpu0", "gpu1")
			game := must(t, acquire(bs[0], Request{Engine: "game", Priority: Hold, Pinned: true}))
			joined := make(chan string, 2)
			shareQueued = func(engine, card string) {
				if engine == "second" && card == "gpu0" {
					for _, q := range bs[0].Status().Waiting {
						if q.Engine == engine {
							if _, err := bs[0].Queue(q.ID, action, "foreground"); err != nil {
								t.Error(err)
							}
						}
					}
				}
				if card == "gpu1" {
					joined <- engine
				}
			}
			t.Cleanup(func() { shareQueued = nil })
			start := func(name string) chan gangResult {
				ch := acquireAll(bs, Request{Engine: name, Priority: Interactive, Wait: time.Second})
				select {
				case got := <-joined:
					if got != name {
						t.Fatalf("joined %s, want %s", got, name)
					}
				case <-time.After(time.Second):
					t.Fatal("did not join both queues")
				}
				return ch
			}
			first := start("first")
			second := start("second")
			tickAll(bs)
			for _, b := range bs {
				if order := queueOrder(b); !slices.Equal(order, []string{"second", "first"}) {
					t.Errorf("%s: order %v", b.cfg.Card, order)
				}
			}
			game.Release()
			tickAll(bs)
			for _, ch := range []chan gangResult{second, first} {
				got := <-ch
				if got.err != nil || len(got.ls) != 2 {
					t.Errorf("got %d shares, %v", len(got.ls), got.err)
				}
				for _, l := range got.ls {
					l.Release()
				}
				tickAll(bs)
			}
		})
	}
}

// A hold is a pin and a training owns the card's lock even while it
// waits. No queue command can move either one or throw it out.
func TestQueueCannotChangeAHoldOrTraining(t *testing.T) {
	for _, kind := range []string{"hold", "training"} {
		for _, action := range []QueueAction{QueueBump, QueuePrio, QueueDrop} {
			t.Run(kind+"/"+string(action), func(t *testing.T) {
				b, _, _ := setup(t, procs.Map{})
				game := must(t, acquire(b, Request{Engine: "game", Priority: Hold, Pinned: true}))
				r := Request{Engine: "next", Priority: Hold, Pinned: true}
				if kind == "training" {
					r = Request{Engine: "next", Training: true}
				}
				w := acquireW(b, r)
				firstReason(t, w)
				id := waiterID(t, b, r.Engine)
				if detail, err := b.Queue(id, action, "batch"); err == nil || !strings.Contains(err.Error(), kind) {
					t.Errorf("%s %s = %q, %v, want a refusal naming the %s", action, id, detail, err, kind)
				}
				events, _, _ := b.Events(0, false)
				for _, e := range events {
					if e.Kind == proto.EvQueueOverride {
						t.Errorf("recorded a refused change: %+v", e)
					}
				}
				game.Release()
				next := must(t, w.ch)
				defer next.Release()
				if next.ID() != id || next.l.prio != Hold || !next.l.pinned {
					t.Fatal("the original waiter did not get its pin")
				}
			})
		}
	}
}

// The operator reorders the queue: a bump puts a waiter first in its class,
// a prio moves it to another class, a drop refuses it. Each is an event, and
// the next grant follows the new order.
func TestQueueOverride(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	holder := must(t, acquire(b, Request{Engine: "holder", Priority: Foreground, Pinned: true}))
	a := acquire(b, Request{Engine: "a", Priority: Interactive})
	time.Sleep(10 * time.Millisecond)
	bb := acquire(b, Request{Engine: "bb", Priority: Interactive})
	time.Sleep(10 * time.Millisecond)
	c := acquire(b, Request{Engine: "c", Priority: Batch})
	time.Sleep(20 * time.Millisecond)
	if got := queueOrder(b); !slices.Equal(got, []string{"a", "bb", "c"}) {
		t.Fatalf("queue = %v, want priority then arrival", got)
	}

	if _, err := b.Queue(waiterID(t, b, "bb"), QueueBump, ""); err != nil {
		t.Fatal(err)
	}
	if got := queueOrder(b); !slices.Equal(got, []string{"bb", "a", "c"}) {
		t.Fatalf("after bump bb: %v", got)
	}
	detail, err := b.Queue(waiterID(t, b, "c"), QueuePrio, "foreground")
	if err != nil || detail != "priority batch -> foreground by the operator" {
		t.Fatalf("prio c: %q, %v", detail, err)
	}
	if got := queueOrder(b); !slices.Equal(got, []string{"c", "bb", "a"}) {
		t.Fatalf("after prio c: %v", got)
	}

	if _, err := b.Queue(waiterID(t, b, "c"), QueuePrio, "hold"); err == nil {
		t.Fatal("prio hold was accepted")
	}
	if _, err := b.Queue("nope-9", QueueBump, ""); !IsNotFound(err) {
		t.Fatalf("unknown id: %v, want not found", err)
	}

	if _, err := b.Queue(waiterID(t, b, "a"), QueueDrop, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-a:
		if !errors.Is(r.err, ErrRefused) || !strings.Contains(r.err.Error(), "dropped from the queue by the operator") {
			t.Fatalf("dropped a: %v", r.err)
		}
	case <-time.After(time.Second):
		t.Fatal("dropped waiter still waiting")
	}

	var overrides []string
	events, _, _ := b.EventLog().Events(0, false)
	for _, e := range events {
		if e.Kind == proto.EvQueueOverride {
			overrides = append(overrides, e.Engine+": "+e.Detail)
		}
	}
	want := []string{
		"bb: moved to the front of its class by the operator",
		"c: priority batch -> foreground by the operator",
		"a: dropped by the operator",
	}
	if !slices.Equal(overrides, want) {
		t.Fatalf("override events = %q, want %q", overrides, want)
	}

	holder.Release()
	b.Tick(context.Background())
	l := must(t, c)
	pending(t, bb)
	l.Release()
	must(t, bb)
}

// The whole-card job keeps a smaller one waiting. A queue change can put
// the smaller job first when it already fits, without another driver poll.
func TestQueueChangeStartsFittingWaiter(t *testing.T) {
	for _, action := range []QueueAction{QueueBump, QueuePrio} {
		t.Run(string(action), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cards := node(t, "gpu0", "gpu1")
				if action == QueueBump {
					cards = cards[:1]
				}
				first, last := cards[0], cards[len(cards)-1]
				game := must(t, acquire(first, Request{Engine: "game", Priority: Foreground, Needs: 12 * GiB, Pinned: true}))
				big := acquire(first, Request{Engine: "big", Priority: Interactive})
				synctest.Wait()
				small := acquireAll(cards, Request{Engine: "small", Priority: Interactive, Needs: 4 * GiB, Wait: time.Second})
				synctest.Wait()
				if got := queueOrder(first); !slices.Equal(got, []string{"big", "small"}) {
					t.Fatalf("before override: %v", got)
				}
				if _, err := last.Queue(waiterID(t, last, "small"), action, "foreground"); err != nil {
					t.Fatal(err)
				}
				r := <-small
				if r.err != nil || len(r.ls) != len(cards) {
					t.Errorf("new head did not start: %v", r.err)
				}
				for _, l := range r.ls {
					l.Release()
				}
				game.Release()
				first.Tick(t.Context())
				must(t, big).Release()
			})
		})
	}
}

// Acquire is still reporting a wait when the operator drops the request.
// A release in between must not grant it the card.
func TestQueueDropBeforeWaitReturns(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	holder := must(t, acquire(b, Request{Engine: "holder", Priority: Hold, Pinned: true}))
	_, err := b.Acquire(t.Context(), Request{Engine: "job", Priority: Foreground}, func(string) {
		if _, err := b.Queue(waiterID(t, b, "job"), QueueDrop, ""); err != nil {
			t.Fatal(err)
		}
		holder.Release()
		if holds(b, "job") {
			t.Error("a dropped request took the card")
		}
	})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), dropReason) {
		t.Fatalf("dropped acquire: %v", err)
	}
}

// A wake has no Acquire waiting for a refusal. Dropping it leaves the
// engine parked until someone asks for it again.
func TestQueueDropLeavesAWaitingResumeParked(t *testing.T) {
	b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
	adj := adjs(b, map[int]int{100: 0})
	l := warmLease(t, b, c, "vllm", 8*GiB, 100, 101)
	game := must(t, acquire(b, Request{Engine: "game", Priority: Foreground}))
	if err := b.Resume("vllm", false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Queue(l.ID(), QueueDrop, ""); err != nil {
		t.Fatal(err)
	}
	game.Release()
	b.Tick(t.Context())
	select {
	case <-l.Resumed():
		t.Fatal("a dropped wake was granted")
	default:
	}
	st := b.Status()
	if len(st.Waiting) != 0 || len(st.Leases) != 1 || st.Leases[0].State != "parked" ||
		st.ParkedBytes != 8*GiB || adj[100] != parkedOOMScoreAdj {
		t.Fatalf("after drop: waiting %v, leases %v, parked %d, oom_score_adj %v", st.Waiting, st.Leases, st.ParkedBytes, adj)
	}
	if err := b.Resume("vllm", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-l.Resumed():
	case <-time.After(time.Second):
		t.Fatal("the next wake was not granted")
	}
}

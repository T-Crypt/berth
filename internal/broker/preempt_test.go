// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

// A strictly higher-priority waiter tells the batch holder how long its
// drain may wait at a boundary: a job that never idles cannot keep the card.
func TestHigherPriorityDrainCarriesCeiling(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	b.cfg.PreemptAfter = 2 * time.Minute
	holder := must(t, acquire(b, Request{Engine: "train", Priority: Batch, Needs: 20 * GiB}))

	acquireW(b, Request{Engine: "game", Priority: Foreground, Needs: 20 * GiB})

	select {
	case d := <-holder.Drains():
		if d.MaxWait != 2*time.Minute {
			t.Errorf("drain ceiling = %s, want 2m", d.MaxWait)
		}
	case <-time.After(time.Second):
		t.Fatal("the batch holder was not asked to drain")
	}
}

// An equal-priority drain stays unbounded: the ceiling is for a strictly
// higher priority only.
func TestEqualPriorityDrainHasNoCeiling(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	b.cfg.PreemptAfter = 2 * time.Minute
	holder := must(t, acquire(b, Request{Engine: "chat", Priority: Interactive, Needs: 20 * GiB}))

	acquireW(b, Request{Engine: "other", Priority: Interactive, Needs: 20 * GiB})

	select {
	case d := <-holder.Drains():
		if d.MaxWait != 0 {
			t.Errorf("drain ceiling = %s, want none for an equal priority", d.MaxWait)
		}
	case <-time.After(time.Second):
		t.Fatal("the equal-priority holder was not asked to drain")
	}
}

// A higher-priority waiter that arrives during a drain with no ceiling puts
// one on it: the drain is updated in place, not counted or announced again.
func TestHigherPriorityTightensARunningDrain(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	b.cfg.PreemptAfter = 2 * time.Minute
	holder := must(t, acquire(b, Request{Engine: "chat", Priority: Interactive, Needs: 20 * GiB}))

	// An equal-priority waiter starts the drain without a ceiling.
	acquireW(b, Request{Engine: "other", Priority: Interactive, Needs: 20 * GiB})
	select {
	case d := <-holder.Drains():
		if d.MaxWait != 0 {
			t.Fatalf("first drain ceiling = %s, want none", d.MaxWait)
		}
	case <-time.After(time.Second):
		t.Fatal("the equal-priority holder was not asked to drain")
	}

	game := acquireW(b, Request{Engine: "game", Priority: Foreground, Needs: 20 * GiB})
	firstReason(t, game)
	select {
	case d := <-holder.Drains():
		if d.MaxWait != 2*time.Minute {
			t.Errorf("tightened ceiling = %s, want 2m", d.MaxWait)
		}
	case <-time.After(time.Second):
		t.Fatal("the running drain did not hear the higher priority's ceiling")
	}
	if n := b.counters.Drains; n != 1 {
		t.Errorf("drain count = %d, want 1: the update is not a second drain", n)
	}
	var draining int
	evs, _, _ := b.Events(0, false)
	for _, e := range evs {
		if e.Kind == proto.EvDraining {
			draining++
		}
	}
	if draining != 1 {
		t.Errorf("lease.draining events = %d, want 1: the update is not a second drain", draining)
	}
}

// A drain the runner has not read yet is replaced, not left stale: the
// ceiling that reaches it is the newest one.
func TestTighterCeilingReplacesAnUnreadDrain(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	b.cfg.PreemptAfter = 2 * time.Minute
	holder := must(t, acquire(b, Request{Engine: "chat", Priority: Interactive, Needs: 20 * GiB}))

	acquireW(b, Request{Engine: "other", Priority: Interactive, Needs: 20 * GiB})
	if d := <-holder.Drains(); d.MaxWait != 0 {
		t.Fatalf("first drain ceiling = %s, want none", d.MaxWait)
	}

	// Start another drain and leave it unread, then tighten it.
	b.mu.Lock()
	b.drain(holder.l, "window closed", 0)
	b.mu.Unlock()
	game := acquireW(b, Request{Engine: "game", Priority: Foreground, Needs: 20 * GiB})
	firstReason(t, game)

	select {
	case d := <-holder.Drains():
		if d.MaxWait != 2*time.Minute {
			t.Errorf("ceiling after replacement = %s, want 2m", d.MaxWait)
		}
	case <-time.After(time.Second):
		t.Fatal("no ceiling arrived")
	}
}

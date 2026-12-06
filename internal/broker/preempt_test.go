// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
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

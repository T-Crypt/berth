// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

// A runner that refuses a drain keeps its engine. The lease returns to
// active, the event names why, and the scheduler asks again after the
// pause instead of leaving the card blocked for good. (#386)
func TestRefusedDrainReturnsTheLeaseToActive(t *testing.T) {
	old := drainRetryPause
	drainRetryPause = 20 * time.Millisecond
	defer func() { drainRetryPause = old }()

	b, c, _ := setup(t, procs.Map{101: 100})
	holder := must(t, acquire(b, Request{Engine: "tagger", Priority: Batch}))
	holder.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "tagger", Used: 22 * GiB})
	b.Tick(context.Background())

	ch := acquire(b, Request{Engine: "p3", Priority: Interactive})
	pending(t, ch)
	if why := drained(t, holder); !strings.Contains(why, "p3") {
		t.Fatalf("drain reason = %q, want the waiter", why)
	}

	holder.DrainRefused("no readable slot boundary")
	if st := statusOf(t, b, "tagger"); st.State != "active" {
		t.Fatalf("state after a refused drain = %s, want active", st.State)
	}
	if ev := event(t, b, proto.EvDrainRefused); ev.Detail != "no readable slot boundary" {
		t.Fatalf("event detail = %q", ev.Detail)
	}
	noDrain(t, holder) // the pause keeps the scheduler off the holder

	time.Sleep(30 * time.Millisecond)
	b.Tick(context.Background())
	if why := drained(t, holder); !strings.Contains(why, "p3") {
		t.Fatalf("second drain reason = %q, want the waiter", why)
	}
}

// A refusal that arrives after the lease already moved on changes nothing.
func TestRefusedDrainOnAParkedLeaseIsIgnored(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	holder := must(t, acquire(b, Request{Engine: "tagger", Priority: Batch}))
	holder.DrainRefused("no readable slot boundary")
	if st := statusOf(t, b, "tagger"); st.State != "active" {
		t.Fatalf("state = %s, want active", st.State)
	}
	// A lease that is not draining has no drain to take back; the event
	// must not appear for it.
	evs, _, _ := b.Events(0, false)
	for _, ev := range evs {
		if ev.Kind == proto.EvDrainRefused {
			t.Fatalf("an idle lease reported a refused drain: %+v", ev)
		}
	}
}

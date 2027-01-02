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
func TestRefusedDrainOnAnIdleLeaseIsIgnored(t *testing.T) {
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

// A runner can refuse a stop while its model is still off the card.
// No wake happened, so it must still be possible to resume that model.
func TestRefusedDrainKeepsAParkedLease(t *testing.T) {
	for _, how := range []string{"stop", "unpark", "ttl"} {
		t.Run(how, func(t *testing.T) {
			b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
			now := time.Now()
			b.nowFn = func() time.Time { return now }
			l := warmLease(t, b, c, "atlas", 8*GiB, 100, 101)
			now = now.Add(time.Minute)
			before := b.Status()
			switch how {
			case "stop":
				if _, err := b.Stop("atlas"); err != nil {
					t.Fatal(err)
				}
			case "unpark":
				if ids := b.Unpark("atlas"); len(ids) != 1 {
					t.Fatal(ids)
				}
			case "ttl":
				b.cfg.ParkTTL = time.Second
				b.Tick(t.Context())
			}
			drained(t, l)
			during := b.Status().ParkedBytes
			l.DrainRefused("no readable slot boundary")
			b.Tick(t.Context())
			after := b.Status()
			row := statusOf(t, b, "atlas")
			if row.State != "parked" || row.ParkedSince != before.Leases[0].ParkedSince ||
				during != before.ParkedBytes || after.ParkedBytes != before.ParkedBytes {
				t.Fatalf("after refusal: state %s, parked %.2fs, bytes %d -> %d -> %d",
					row.State, row.ParkedSince, before.ParkedBytes, during, after.ParkedBytes)
			}
			if how == "ttl" {
				select {
				case <-l.Drains():
					t.Fatal("eviction retried before the pause")
				default:
				}
				now = now.Add(drainRetryPause)
				b.Tick(t.Context())
				drained(t, l)
				return
			}
			if err := b.Resume("atlas", false); err != nil {
				t.Fatal(err)
			}
			select {
			case <-l.Resumed():
			case <-time.After(time.Second):
				t.Fatal("no resume after refusal")
			}
		})
	}
}

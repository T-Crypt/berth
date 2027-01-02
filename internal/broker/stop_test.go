// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// What Stop asks: the engine's attached leases, by name or by group. And
// what it refuses: an engine no lease answers to.

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

// Three leases share the card: two with a run attached, one without. Stop
// asks the attached ones, by name and by group, and refuses the rest.
func TestStopAsksTheEnginesLeases(t *testing.T) {
	tree := procs.Fake{Starts: map[int]uint64{101: 1, 102: 2}}
	b, c, _ := setup(t, tree)
	a := must(t, acquire(b, Request{Engine: "a", Needs: 8 * GiB}))
	a.Attach(101)
	fam := must(t, acquire(b, Request{Engine: "b", Group: "fam", Needs: 8 * GiB}))
	fam.Attach(102)
	must(t, acquire(b, Request{Engine: "c", Needs: 8 * GiB}))
	c.set(gpu.Proc{PID: 101, Name: "a", Used: 8 * GiB}, gpu.Proc{PID: 102, Name: "b", Used: 8 * GiB})
	b.Tick(context.Background())

	// A second ask while the reason is still on its way is dropped: the
	// lease is already being stopped, and it is booked only once.
	for _, want := range []string{"a", "a"} {
		ids, err := b.Stop(want)
		if err != nil {
			t.Fatalf("stop(%s): %v", want, err)
		}
		if len(ids) != 1 || ids[0] != "a-1" {
			t.Fatalf("stop(%s) = %v, want [a-1]", want, ids)
		}
	}
	if n := drainingEvents(b, "a-1"); n != 1 {
		t.Fatalf("a-1 draining events = %d, want 1", n)
	}
	if why := drained(t, a); why != "stopped by berth stop" {
		t.Fatalf("drain reason = %q", why)
	}

	ids, err := b.Stop("fam")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "b-2" {
		t.Fatalf("stop(fam) = %v, want [b-2]", ids)
	}
	if why := drained(t, fam); why != "stopped by berth stop" {
		t.Fatalf("drain reason = %q", why)
	}

	// By ID, not position: on a coarse clock (Windows) the three leases share
	// one age, and the status order between them is not fixed.
	st := b.Status()
	states := map[string]string{}
	for _, l := range st.Leases {
		states[l.ID] = l.State
	}
	if want := map[string]string{"a-1": "draining", "b-2": "draining", "c-3": "active"}; !maps.Equal(states, want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
	if st.Counters.Drains != 2 {
		t.Fatalf("drains = %d, want 2", st.Counters.Drains)
	}
	for _, name := range []string{"c", "nobody"} {
		if _, err := b.Stop(name); err == nil || !strings.Contains(err.Error(), "no running engine named "+name+" under a lease") {
			t.Fatalf("stop(%s) err = %v, want the no-running-engine error", name, err)
		}
	}
}

func drainingEvents(b *Broker, lease string) int {
	evs, _, _ := b.Events(0, false)
	n := 0
	for _, e := range evs {
		if e.Kind == proto.EvDraining && e.Lease == lease {
			n++
		}
	}
	return n
}

// The pin keeps the scheduler off a lease; a person who runs berth stop
// means stop, and the lease is asked like any other.
func TestStopOverridesAPinnedLease(t *testing.T) {
	tree := procs.Fake{Starts: map[int]uint64{101: 1}}
	b, c, _ := setup(t, tree)
	a := must(t, acquire(b, Request{Engine: "a", Pinned: true, Needs: 8 * GiB}))
	a.Attach(101)
	c.set(gpu.Proc{PID: 101, Name: "a", Used: 8 * GiB})
	b.Tick(context.Background())

	ids, err := b.Stop("a")
	if err != nil || len(ids) != 1 || ids[0] != "a-1" {
		t.Fatalf("stop = %v, %v", ids, err)
	}
	if why := drained(t, a); why != "stopped by berth stop" {
		t.Fatalf("drain reason = %q", why)
	}
}

// A released lease is not a target: whatever its processes still hold is
// berth reclaim's business, and Stop says so rather than asking twice.
func TestStopRefusesAReleasedLease(t *testing.T) {
	tree := procs.Fake{Starts: map[int]uint64{101: 1}}
	b, c, _ := setup(t, tree)
	a := must(t, acquire(b, Request{Engine: "a", Needs: 8 * GiB}))
	a.Attach(101)
	c.set(gpu.Proc{PID: 101, Name: "a", Used: 8 * GiB})
	b.Tick(context.Background())
	a.Release()
	b.Tick(context.Background())

	st := b.Status()
	if len(st.Leases) != 1 || st.Leases[0].State != "releasing" {
		t.Fatalf("state after release = %+v", st.Leases)
	}
	if _, err := b.Stop("a"); err == nil || !strings.Contains(err.Error(), "no running engine named a under a lease") {
		t.Fatalf("stop err = %v, want the no-running-engine error", err)
	}
}

// An operator asking the model to stop expects its process to exit. Even
// a drain that started for a waiter must not turn that stop into a park.
func TestStopDoesNotParkTheEngine(t *testing.T) {
	for _, when := range []string{"active", "draining", "refused"} {
		t.Run(when, func(t *testing.T) {
			b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
			l := must(t, acquire(b, Request{Engine: "atlas", Group: "chat", Needs: 8 * GiB}))
			l.Attach(100)
			c.set(gpu.Proc{PID: 101, Name: "atlas", Used: 8 * GiB})
			b.Tick(t.Context())

			var next chan result
			if when == "draining" {
				next = acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
				drained(t, l)
			}
			if _, err := b.Stop("chat"); err != nil {
				t.Fatal(err)
			}
			drained(t, l)
			if when == "refused" {
				l.DrainRefused("no readable slot boundary")
				// A later scheduler drain can still park the same engine.
				later := b.now().Add(drainRetryPause)
				b.nowFn = func() time.Time { return later }
				next = acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
				drained(t, l)
				if ok, why := l.Park(); !ok {
					t.Fatal(why)
				}
				l.Parked()
			} else {
				if ok, _ := l.Park(); ok {
					t.Fatal("an explicit stop admitted a park")
				}
				if ev := event(t, b, proto.EvParkRefused); ev.Lease != l.ID() || !strings.Contains(ev.Detail, "berth stop") {
					t.Fatalf("park refusal = %+v", ev)
				}
				if got := statusOf(t, b, "atlas").State; got != "draining" {
					t.Fatalf("after stop = %s", got)
				}
				l.Release()
			}
			c.set()
			b.Tick(t.Context())
			if next != nil {
				must(t, next).Release()
			}
		})
	}
}

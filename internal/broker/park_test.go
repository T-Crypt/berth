// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// Park, driven through the lease table: admission over fake RAM readings,
// the parked transition on a later card read, grants beside a small
// residual, eviction of a big one, and the eviction table's three reasons.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/park"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

// parkSetup is a broker whose RAM readings the test holds, with the park
// floor small so admission is the variable under test.
func parkSetup(t *testing.T, tree procs.Tree, avail uint64, pressure float64) (*Broker, *card, *reports) {
	t.Helper()
	b, c, r := setup(t, tree)
	b.cfg.ParkFloor = 1 * GiB
	b.cfg.ParkResidualMax = 2 * GiB
	b.cfg.MemAvailable = func() uint64 { return avail }
	b.cfg.MemPressure = func() float64 { return pressure }
	return b, c, r
}

// warmLease is warmLeaseAs for a whole-card lease at the default priority.
func warmLease(t *testing.T, b *Broker, c *card, engine string, peak uint64, root, eng int) *Lease {
	t.Helper()
	return warmLeaseAs(t, b, c, Request{Engine: engine, Needs: peak}, root, eng)
}

// warmLeaseAs takes a lease through acquire, its measured peak, a drain, and
// admission into parking; the residual lands on the card and the lease
// becomes parked. The foreground waiter that triggered the drain is granted
// once the memory freed, and releases, so the queue ends empty. The request
// is the test's own: its priority, the hours its lease is held to.
func warmLeaseAs(t *testing.T, b *Broker, c *card, r Request, root, eng int) *Lease {
	t.Helper()
	l := must(t, acquire(b, r))
	parkGrantedLease(t, b, c, l, r, root, eng)
	return l
}

// parkGrantedLease drives an existing grant through a park and releases
// the waiter that requested the drain.
func parkGrantedLease(t *testing.T, b *Broker, c *card, l *Lease, r Request, root, eng int) {
	t.Helper()
	l.Attach(root)
	c.set(gpu.Proc{PID: eng, Name: r.Engine + "-engine", Used: r.Needs})
	b.Tick(context.Background())

	w := acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park refused: %s", why)
	}
	c.set(gpu.Proc{PID: eng, Name: r.Engine + "-engine", Used: 512 << 20})
	l.Parked()
	b.Tick(context.Background())
	lw := must(t, w)
	lw.Release()
	b.Tick(context.Background())
}

func parkTree(root, eng int) procs.Fake {
	return procs.Fake{
		Parents: map[int]int{eng: root, root: 1},
		Starts:  map[int]uint64{root: 1, eng: 1},
	}
}

// Admission: the readings admit a parking lease, and a refusal carries its
// why line while the drain runs as today.
func TestParkAdmission(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	warmLease(t, b, c, "vllm", 8*GiB, 100, 101)
	if st := b.Status(); len(st.Leases) != 1 || st.Leases[0].State != "parked" {
		t.Fatalf("leases = %+v, want parked", st.Leases)
	}

	// A second park into RAM that cannot take it: refused with the why.
	tree.Parents[102], tree.Parents[103] = 103, 1
	tree.Starts[102], tree.Starts[103] = 1, 1
	m := must(t, acquire(b, Request{Engine: "sglang", Needs: 4 * GiB}))
	m.Attach(103)
	c.set(
		gpu.Proc{PID: 101, Name: "vllm-engine", Used: 512 << 20},
		gpu.Proc{PID: 102, Name: "sglang-engine", Used: 4 * GiB},
	)
	b.Tick(context.Background())
	// The waiter only triggers the drain; its patience must outlast a slow runner.
	w := acquire(b, Request{Engine: "next2", Priority: Foreground, Wait: 2 * time.Second})
	pending(t, w)
	drained(t, m)
	b.cfg.MemAvailable = func() uint64 { return 4 * GiB }
	ok, why := m.Park()
	if ok || !strings.Contains(why, "park refused") || !strings.Contains(why, "available above the floor") {
		t.Fatalf("park = %v %q, want a refusal with the why line", ok, why)
	}
	st := b.Status()
	var refused *proto.Lease
	for i := range st.Leases {
		if st.Leases[i].Engine == "sglang" {
			refused = &st.Leases[i]
		}
	}
	if refused == nil || refused.State != "draining" {
		t.Fatalf("leases = %+v, want the refused lease back on today's ladder", st.Leases)
	}
}

// A park whose footprint was never measured is refused: there is nothing
// to hold in RAM.
func TestParkRefusedWithoutAFootprint(t *testing.T) {
	b, _, _ := parkSetup(t, procs.Map{}, 8*GiB, 0)
	l := must(t, acquire(b, Request{Engine: "vllm"}))
	w := acquire(b, Request{Engine: "next", Priority: Foreground})
	pending(t, w)
	drained(t, l)
	ok, why := l.Park()
	if ok || !strings.Contains(why, "never held card memory") {
		t.Fatalf("park = %v %q", ok, why)
	}
	evs, _, _ := b.Events(0, false)
	if len(evs) == 0 || evs[len(evs)-1].Kind != proto.EvParkRefused {
		t.Fatalf("last event = %+v, want the refusal", evs)
	}
}

// The parked transition needs a card read after the park call; the residual
// counts as held from then on, the engine is never a stowaway, and status
// carries the footprint and the parked age.
func TestParkingBecomesParkedOnALaterRead(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, r := parkSetup(t, tree, 16*GiB, 0)
	l := must(t, acquire(b, Request{Engine: "vllm", Needs: 8 * GiB}))
	l.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 8 * GiB})
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park refused: %s", why)
	}

	// A card read before the park call parks nothing.
	b.Tick(context.Background())
	if st := b.Status(); st.Leases[0].State != "parking" {
		t.Fatalf("state = %s, want parking before the call", st.Leases[0].State)
	}

	c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 512 << 20})
	l.Parked()
	b.Tick(context.Background())
	st := b.Status()
	if st.Leases[0].State != "parked" || st.Leases[0].ParkedSince <= 0 {
		t.Fatalf("lease = %+v, want parked with an age", st.Leases[0])
	}
	if st.ParkedBytes != 8*GiB {
		t.Fatalf("parked bytes = %d, want the 8 GiB footprint", st.ParkedBytes)
	}
	if len(st.Squatters) != 0 || len(r.seen) != 0 {
		t.Fatalf("squatters = %+v, reports = %v", st.Squatters, r.seen)
	}

	// The residual is held, never free: a request that cannot fit beside
	// it waits.
	big := acquire(b, Request{Engine: "big", Needs: 24 * GiB})
	b.Tick(context.Background())
	pending(t, big)
}

// A park that leaves too much on the card is given up after the grace: the
// runner is told to stop the engine the usual way.
func TestParkResidualTooBigGivesUp(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	b.cfg.ReleaseGrace = time.Millisecond

	l := must(t, acquire(b, Request{Engine: "vllm", Needs: 8 * GiB}))
	l.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 8 * GiB})
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park refused: %s", why)
	}

	// The card read after the park call still shows 4 GiB, past the max.
	c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 4 * GiB})
	l.Parked()
	time.Sleep(5 * time.Millisecond)
	b.Tick(context.Background())

	if why := drained(t, l); !strings.Contains(why, "park did not free the card") {
		t.Fatalf("drain reason %q", why)
	}
	if st := b.Status(); len(st.Leases) != 1 || st.Leases[0].State != "draining" {
		t.Fatalf("leases = %+v, want it back on the ladder", st.Leases)
	}
}

// A sized waiter builds beside a parked engine's residual.
func TestSizedWaiterFitsBesideParked(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	warmLease(t, b, c, "vllm", 8*GiB, 100, 101)
	must(t, acquire(b, Request{Engine: "chat", Needs: 20 * GiB}))
}

// A whole-card waiter is granted beside a small residual, with the grant
// event naming what it sits next to; a big residual is evicted first.
func TestWholeCardWaiterBesideParked(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	warmLease(t, b, c, "vllm", 8*GiB, 100, 101)
	c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 1 * GiB})
	b.Tick(context.Background())

	_, live, stop := b.Events(0, true)
	next := acquire(b, Request{Engine: "next"})
	var granted *proto.Event
	for e := range live {
		if e.Kind == proto.EvGranted && e.Engine == "next" {
			granted = &e
			break
		}
	}
	stop()
	if granted == nil {
		t.Fatal("the whole-card waiter was never granted")
	}
	if !strings.Contains(granted.Detail, "beside parked vllm (1024 MiB)") {
		t.Fatalf("grant detail = %q", granted.Detail)
	}
	must(t, next).Release()
	b.Tick(context.Background())

	// Two parked engines whose residuals together pass the max, each
	// under it: the waiter evicts the least recently parked one and is
	// granted beside the other.
	b2, c2, _ := parkSetup(t, procs.Fake{
		Parents: map[int]int{101: 100, 100: 1, 201: 200, 200: 1},
		Starts:  map[int]uint64{100: 1, 101: 1, 200: 1, 201: 1},
	}, 32*GiB, 0)
	first := warmLease(t, b2, c2, "first", 8*GiB, 100, 101)
	// Setting up the second takes the first's process off the card for a
	// while; once it is back, the parked lease owns it again.
	second := warmLease(t, b2, c2, "second", 8*GiB, 200, 201)
	c2.set(gpu.Proc{PID: 101, Name: "first-engine", Used: 1536 << 20},
		gpu.Proc{PID: 201, Name: "second-engine", Used: 1536 << 20})
	b2.Tick(context.Background())
	warm := acquire(b2, Request{Engine: "warm"})
	pending(t, warm)
	if why := drained(t, first); why != "warm (batch) needs the card" {
		t.Fatalf("eviction drain reason %q", why)
	}
	select {
	case why := <-second.Drains():
		t.Fatalf("the more recently parked lease was drained too: %q", why)
	default:
	}
	first.Release()
	c2.set(gpu.Proc{PID: 201, Name: "second-engine", Used: 1536 << 20})
	b2.Tick(context.Background())
	must(t, warm).Release()
}

// The eviction table: past the ttl, under the RAM floor, and under memory
// pressure. Each evicted lease is drained with its why.
func TestParkedEnginesAreEvicted(t *testing.T) {
	tree := parkTree(100, 101)
	tests := []struct {
		name     string
		age      time.Duration
		avail    uint64
		pressure float64
		want     string // a substring of the eviction why
	}{
		{"past the ttl", 45 * time.Minute, 16 * GiB, 0, "past the ttl"},
		{"under the RAM floor", time.Minute, 0, 0, "under the floor"},
		{"memory pressure", time.Minute, 16 * GiB, 11.0, "pressure"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, c, _ := parkSetup(t, tree, 16*GiB, 0)
			l := warmLease(t, b, c, "vllm", 8*GiB, 100, 101)
			b.cfg.MemAvailable = func() uint64 { return tt.avail }
			b.cfg.MemPressure = func() float64 { return tt.pressure }
			b.mu.Lock()
			l.l.parkedAt = time.Now().Add(-tt.age)
			b.mu.Unlock()

			b.Tick(context.Background())
			select {
			case why := <-l.Drains():
				if !strings.Contains(why.Reason, "evicted") || !strings.Contains(why.Reason, tt.want) {
					t.Fatalf("eviction drain reason %q, want %q", why, tt.want)
				}
			case <-time.After(time.Second):
				t.Fatal("the parked engine was not evicted")
			}
		})
	}
}

// An engine's park_ttl stops it sooner than the node's ttl: ComfyUI kept up
// on a drain gives its context back minutes later, not half an hour.
func TestParkedEngineOwnTTL(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	l := warmLease(t, b, c, "comfyui", 8*GiB, 100, 101)
	b.cfg.MemAvailable = func() uint64 { return 16 * GiB }
	b.cfg.MemPressure = func() float64 { return 0 }
	b.mu.Lock()
	l.l.parkTTL = 5 * time.Minute
	l.l.parkedAt = time.Now().Add(-6 * time.Minute)
	b.mu.Unlock()

	b.Tick(context.Background())
	select {
	case why := <-l.Drains():
		if !strings.Contains(why.Reason, "past the ttl") {
			t.Fatalf("eviction drain reason %q, want past the ttl", why)
		}
	case <-time.After(time.Second):
		t.Fatal("the parked engine outlived its own ttl")
	}
}

// A resume puts the parked lease back in the queue at its own priority,
// and the grant closes the resume signal for the runner's connection.
func TestResumeGrantsTheParkedLease(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	l := warmLease(t, b, c, "vllm", 8*GiB, 100, 101)

	// An engine that is not parked is refused, so the caller starts it
	// the normal way.
	if err := b.Resume("nobody", false); err == nil || !strings.Contains(err.Error(), "not parked") {
		t.Fatalf("resume = %v", err)
	}

	// Priorities still apply: a foreground holder keeps the card from a
	// batch resume.
	game := must(t, acquire(b, Request{Engine: "game", Priority: Foreground}))
	if err := b.Resume("vllm", false); err != nil {
		t.Fatal(err)
	}
	if st := b.Status(); len(st.Waiting) != 1 || st.Waiting[0].Engine != "vllm" {
		t.Fatalf("waiting = %+v, want the resumed lease queued", st.Waiting)
	}
	game.Release()
	b.Tick(context.Background())
	select {
	case <-l.Resumed():
	case <-time.After(time.Second):
		t.Fatal("the resumed lease was never granted")
	}
	if st := b.Status(); len(st.Leases) != 1 || st.Leases[0].State != "active" {
		t.Fatalf("leases = %+v", st.Leases)
	}
}

// A wake keeps the lease but takes a fresh place in line. Neither a
// promotion nor the reason for the previous wait belongs to this one.
func TestResumeStartsANewWait(t *testing.T) {
	for _, mode := range []string{"bump", "age", "message", "immediate"} {
		t.Run(mode, func(t *testing.T) {
			b, c, _ := parkSetup(t, parkTree(100, 101), 32*GiB, 0)
			clk := newMinClock(turnBase)
			b.nowFn, b.cfg.AgeAfter = clk.now, time.Minute
			b.Cordon(true)
			r := Request{Engine: "chat", Priority: Batch, Needs: 8 * GiB}
			w := acquireW(b, r)
			first := firstReason(t, w)
			switch mode {
			case "bump":
				if _, err := b.Queue(waiterID(t, b, "chat"), QueueBump, ""); err != nil {
					t.Fatal(err)
				}
			case "age":
				clk.set(turnBase.Add(time.Minute))
				b.Tick(t.Context())
				if len(promoted(eventsOf(b))) != 1 {
					t.Fatal("chat did not age")
				}
			}
			b.Cordon(false)
			chat := must(t, w.ch)
			defer chat.Release()
			parkGrantedLease(t, b, c, chat, r, 100, 101)

			b.Cordon(mode != "immediate")
			collisions := b.Status().Counters.CollisionsAvoided
			join := func(p Priority) *waitAcquire {
				next := acquireW(b, Request{Engine: "fresh", Priority: p, Needs: 4 * GiB})
				firstReason(t, next)
				return next
			}
			var fresh *waitAcquire
			if mode == "bump" {
				fresh = join(Batch) // same class, earlier arrival
			}
			if err := b.Resume("chat", false); err != nil {
				t.Fatal(err)
			}
			if mode == "age" {
				fresh = join(Interactive) // higher class, later arrival
			}
			switch mode {
			case "bump", "age":
				if got := strings.Join(queueOrder(b), ","); got != "fresh,chat" {
					t.Errorf("wake inherited previous %s: order %s", mode, got)
				}
			case "message":
				select {
				case why := <-chat.Waits():
					if why != first {
						t.Errorf("new wait = %q, want %q", why, first)
					}
				default:
					t.Error("missing new wait message for the same cordon")
				}
			case "immediate":
				if got := b.Status().Counters.CollisionsAvoided; got != collisions {
					t.Errorf("immediate wake counted the old wait again: %d -> %d", collisions, got)
				}
			}
			b.Cordon(false)
			if fresh != nil {
				must(t, fresh.ch).Release()
			}
			select {
			case <-chat.Resumed():
			default:
				t.Fatal("wake was not granted")
			}
		})
	}
}

// Park and resume cycle as often as switches need: the resume signal is one
// token per grant, sent again on the next cycle, and never a closed
// channel that would double-close on the second one.
func TestParkAndResumeCycleTwice(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	l := warmLease(t, b, c, "vllm", 8*GiB, 100, 101)

	for cycle := 1; cycle <= 2; cycle++ {
		if err := b.Resume("vllm", false); err != nil {
			t.Fatalf("cycle %d: resume: %v", cycle, err)
		}
		select {
		case <-l.Resumed():
		case <-time.After(time.Second):
			t.Fatalf("cycle %d: the resumed lease was never granted", cycle)
		}

		// One grant, one token: a second receive must not answer.
		select {
		case <-l.Resumed():
			t.Fatalf("cycle %d: the grant token was received twice", cycle)
		case <-time.After(50 * time.Millisecond):
		}

		// Back on the card at full footprint, the next whole-card waiter
		// evicts the lease, and it parks again.
		c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 8 * GiB})
		b.Tick(context.Background())
		w := acquire(b, Request{Engine: "switch" + strconv.Itoa(cycle), Priority: Foreground, Needs: 20 * GiB})
		pending(t, w)
		drained(t, l)
		if ok, why := l.Park(); !ok {
			t.Fatalf("cycle %d: park refused: %s", cycle, why)
		}
		c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 512 << 20})
		l.Parked()
		b.Tick(context.Background())

		// The waiter holds the card beside the parked residual; it leaves
		// so the next cycle's grant can land.
		must(t, w).Release()
	}
}

// A waiter that arrives while an engine is still parking waits for the park
// to finish: the parking engine still holds its weights, and draining it
// mid-park would throw the park away.
func TestWaiterDoesNotEvictAParkingEngine(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	l := must(t, acquire(b, Request{Engine: "vllm", Needs: 8 * GiB}))
	l.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 8 * GiB})
	b.Tick(context.Background())
	// A whole-card foreground waiter drains the holder, which parks.
	w := acquire(b, Request{Engine: "whole", Priority: Foreground})
	pending(t, w)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park refused: %s", why)
	}

	// While it parks, the card still holds its 8 GiB: the waiter waits.
	b.Tick(context.Background())
	pending(t, w)
	select {
	case why := <-l.Drains():
		t.Fatalf("the parking engine was drained mid-park: %q", why)
	case <-time.After(200 * time.Millisecond):
	}
	if st := b.Status(); st.Leases[0].State != "parking" {
		t.Fatalf("state = %s, want still parking", st.Leases[0].State)
	}

	// Once parked with a small residual, the waiter is granted beside it.
	c.set(gpu.Proc{PID: 101, Name: "vllm-engine", Used: 512 << 20})
	l.Parked()
	b.Tick(context.Background())
	must(t, w)
}

// parkWholeCard parks an engine that asked for the whole card (ComfyUI asks
// for no size) beside a foreground request that drained it, and lets that
// request keep the card: the shape on a node where llama-swap took the card
// from ComfyUI.
func parkWholeCard(t *testing.T, b *Broker, c *card) (comfy, chat *Lease) {
	t.Helper()
	comfy = must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive}))
	comfy.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 8 * GiB})
	b.Tick(context.Background())

	w := acquire(b, Request{Engine: "llama-swap", Priority: Foreground})
	pending(t, w)
	drained(t, comfy)
	if ok, why := comfy.Park(); !ok {
		t.Fatalf("park refused: %s", why)
	}
	c.set(gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 512 << 20})
	comfy.Parked()
	b.Tick(context.Background())
	return comfy, must(t, w)
}

// A parked engine that holds the whole card comes back once the card is
// free: its own residual is not a holder it waits on (on aphotic the
// resume read "waiting for comfyui [waiting] to free memory" for minutes).
func TestResumeOfAWholeCardEngineDoesNotWaitOnItself(t *testing.T) {
	b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
	comfy, chat := parkWholeCard(t, b, c)
	chat.Release()
	b.Tick(context.Background())

	if err := b.Resume("comfyui", false); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	select {
	case <-comfy.Resumed():
	case <-time.After(time.Second):
		t.Fatalf("the resume was never granted; waiting = %+v", b.Status().Waiting)
	}
}

// A direct client can load a parked engine while its resume waits for
// another holder. The load may come from a new worker of the same run.
func TestDirectLoadWhileWaitingToResume(t *testing.T) {
	for _, pid := range []int{101, 102} {
		t.Run(strconv.Itoa(pid), func(t *testing.T) {
			tree := parkTree(100, 101)
			tree.Parents[102], tree.Starts[102] = 100, 2
			b, c, _ := parkSetup(t, tree, 16*GiB, 0)
			l := warmLease(t, b, c, "warm", 8*GiB, 100, 101)
			defer l.Release()
			game := must(t, acquire(b, Request{Engine: "game", Priority: Hold, Pinned: true}))
			id, err := b.ResumeWithID("warm", false)
			if err != nil || id == 0 {
				t.Fatal(err)
			}
			c.set(gpu.Proc{PID: pid, Name: "worker", Used: b.cfg.ParkResidualMax})
			b.Tick(t.Context())
			if st := b.Status(); len(st.Waiting) != 1 || len(st.Squatters) != 0 {
				t.Errorf("at the residual limit: waiters %v, squatters %v", st.Waiting, st.Squatters)
			}
			c.set(gpu.Proc{PID: pid, Name: "worker", Used: 3 * GiB})
			b.Tick(t.Context())
			if row := leaseRow(t, b, "warm"); row.State != "active" || row.Used != 3*GiB || len(b.Status().Waiting) != 0 {
				t.Fatalf("direct load: state %s, used %d, queue %v", row.State, row.Used, queueOrder(b))
			}
			select {
			case <-l.Resumed():
				l.Awake()
				wantWake(t, b, id, proto.EvResumed)
			default:
				t.Fatal("runner missed the direct load")
			}
			game.Release()
			b.Tick(t.Context())
			select {
			case <-l.Resumed():
				t.Fatal("runner woke again when the hold left")
			default:
			}
		})
	}
}

// A resumed lease released while it still waits (the gateway gave up on
// the wake) leaves the queue: it is never granted afterwards.
func TestReleasedResumeIsNeverGranted(t *testing.T) {
	b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
	comfy, chat := parkWholeCard(t, b, c)
	if err := b.Resume("comfyui", false); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	comfy.Release()
	chat.Release()
	c.set()
	b.Tick(context.Background())
	b.Tick(context.Background())

	select {
	case <-comfy.Resumed():
		t.Fatal("a released lease was granted")
	case <-time.After(100 * time.Millisecond):
	}
	if st := b.Status(); len(st.Waiting) != 0 {
		t.Fatalf("waiting = %+v, want the released lease gone from the queue", st.Waiting)
	}
	for _, l := range b.Status().Leases {
		if l.Engine == "comfyui" && l.State == "active" {
			t.Fatalf("leases = %+v, want no active comfyui", b.Status().Leases)
		}
	}
}

// A resumed lease that has not been granted yet is still parked as far as
// the card is concerned: it holds only the residual the driver measures. On
// aphotic a berth hold waited 1m44s behind ComfyUI's 564 MiB residual with
// nothing left to drain, because the waiting lease counted the whole card
// it had asked for.
func TestHoldIsGrantedBesideAResumedLeasesResidual(t *testing.T) {
	b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
	comfy, chat := parkWholeCard(t, b, c)
	c.set(gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 564 << 20})
	b.Tick(context.Background())

	// The wake waits on llama-swap, which has the whole card.
	if err := b.Resume("comfyui", false); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	if st := b.Status(); len(st.Waiting) != 1 || st.Waiting[0].Engine != "comfyui" {
		t.Fatalf("waiting = %+v, want the resumed comfyui queued", st.Waiting)
	}

	// llama-swap gives way to the hold, and the hold is granted beside the
	// 564 MiB ComfyUI still holds.
	game := acquire(b, Request{Engine: "game", Priority: Hold, Pinned: true})
	if why := drained(t, chat); !strings.Contains(why, "game") {
		t.Fatalf("drain reason %q, want it to name the hold", why)
	}
	chat.Release()
	b.Tick(context.Background())

	hold := granted(t, b, "game", game)
	detail := grantDetail(t, b, "game")
	if want := "beside parked comfyui (564 MiB)"; !strings.Contains(detail, want) {
		t.Fatalf("grant detail = %q, want it to say %q", detail, want)
	}

	// The hold leaves, and the wake ComfyUI waited for lands.
	hold.Release()
	b.Tick(context.Background())
	select {
	case <-comfy.Resumed():
	case <-time.After(time.Second):
		t.Fatalf("the resumed lease never got the card back; waiting = %+v", b.Status().Waiting)
	}
}

// The same rule for a sized request: a resumed whole-card lease leaves its
// residual on the card, not its whole card, so the waiter behind it fits.
func TestSizedWaiterFitsBesideAResumedLeasesResidual(t *testing.T) {
	b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
	comfy, chat := parkWholeCard(t, b, c)
	if err := b.Resume("comfyui", false); err != nil {
		t.Fatal(err)
	}

	game := acquire(b, Request{Engine: "game", Priority: Hold, Needs: 20 * GiB})
	if why := drained(t, chat); !strings.Contains(why, "game") {
		t.Fatalf("drain reason %q, want it to name the waiter", why)
	}
	chat.Release()
	b.Tick(context.Background())

	// llama-swap's memory is gone: the 512 MiB ComfyUI holds leaves room.
	granted(t, b, "game", game)
	if st := b.Status(); len(st.Waiting) != 1 || st.Waiting[0].ID != comfy.ID() {
		t.Fatalf("waiting = %+v, want %s still queued behind the 20 GiB grant", st.Waiting, comfy.ID())
	}
}

// A park call that fails puts the lease back on the drain and says why on
// the event stream, so a park that never works is seen.
func TestParkFailedSaysWhy(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	l := must(t, acquire(b, Request{Engine: "ninfer", Needs: 8 * GiB}))
	l.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "ninfer", Used: 8 * GiB})
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "comfyui", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park refused: %s", why)
	}
	id, err := b.ResumeWithID("ninfer", false)
	if err != nil || id == 0 {
		t.Fatalf("wake = %d, %v", id, err)
	}
	l.ParkFailed("cuda-checkpoint is not on PATH")
	wantWake(t, b, id, proto.EvRefused)
	if st := b.Status(); st.Leases[0].State != "draining" {
		t.Fatalf("state = %s, want draining", st.Leases[0].State)
	}
	evs, _, _ := b.Events(0, false)
	last := evs[len(evs)-1]
	if last.Kind != proto.EvParkRefused || last.Detail != "park failed: cuda-checkpoint is not on PATH; stopping it instead" {
		t.Fatalf("last event = %+v", last)
	}
}

// A second park of the same lease gets the whole release grace for its
// own call. The grace runs from the call that parked it last time
// otherwise, so a park that takes longer than one tick (a 23 GB
// cuda-checkpoint takes 5 s) was given up on at once.
func TestASecondParkGetsItsOwnGrace(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 32*GiB, 0)
	b.cfg.ReleaseGrace = 50 * time.Millisecond
	l := warmLease(t, b, c, "ninfer", 8*GiB, 100, 101)
	if err := b.Resume("ninfer", false); err != nil {
		t.Fatal(err)
	}
	<-l.Resumed()
	c.set(gpu.Proc{PID: 101, Name: "ninfer-engine", Used: 8 * GiB})
	b.Tick(context.Background())
	time.Sleep(100 * time.Millisecond) // the first park's call is now older than the grace

	w := acquire(b, Request{Engine: "comfyui", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park refused: %s", why)
	}
	b.Tick(context.Background()) // the park call is still running: the card is still full
	if st := b.Status().Leases[0]; st.State != "parking" {
		t.Fatalf("state = %s while its park call runs, want parking", st.State)
	}
	c.set(gpu.Proc{PID: 101, Name: "ninfer-engine", Used: 0})
	l.Parked()
	b.Tick(context.Background())
	if st := b.Status().Leases[0]; st.State != "parked" {
		t.Fatalf("state = %s after the park call, want parked", st.State)
	}
	must(t, w).Release()
}

const comfyScope = "/user.slice/user-1000.slice/user@1000.service/app.slice/berth-run-comfyui-b3896af8.scope"

// scopedRAM puts root's run in scope and has that scope's memory.stat read
// mem; every other process runs outside a scope.
func scopedRAM(b *Broker, root int, scope string, mem procs.Mem) {
	b.cfg.Scopes = func(pid int) (string, bool) {
		if pid == root {
			return scope, true
		}
		return "", false
	}
	b.cfg.ScopeMem = func(s string) (procs.Mem, bool) {
		if s == scope {
			return mem, true
		}
		return procs.Mem{}, false
	}
}

// A parked engine holds its scope's anon plus shmem in RAM, not its VRAM
// peak: its weights sit in page cache, which MemAvailable already counts.
// So a second engine's park is admitted on what is really free, and an
// engine with no scope still counts its footprint.
func TestParkedRAMIsTheScopesAnonAndShmem(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 24*GiB, 0)
	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 2 * GiB, File: 9 * GiB, Shmem: 1 * GiB})
	warmLease(t, b, c, "comfyui", 17*GiB, 100, 101)
	if got := b.Status().ParkedBytes; got != 3*GiB {
		t.Fatalf("parked bytes = %d MiB, want 3072 MiB (anon + shmem)", got>>20)
	}

	b.cfg.ParkFloor = 4 * GiB
	b.cfg.MemAvailable = func() uint64 { return 20 * GiB }
	tree.Parents[102], tree.Parents[103] = 103, 1
	tree.Starts[102], tree.Starts[103] = 1, 1
	m := must(t, acquire(b, Request{Engine: "sglang", Needs: 15 * GiB}))
	m.Attach(103)
	c.set(
		gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 512 << 20},
		gpu.Proc{PID: 102, Name: "sglang-engine", Used: 15 * GiB},
	)
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "next2", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, m)
	if ok, why := m.Park(); !ok {
		t.Fatalf("park of 15 GiB beside 3 GiB parked, 20 GiB available, 4 GiB floor: %s", why)
	}

	c.set(
		gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 512 << 20},
		gpu.Proc{PID: 102, Name: "sglang-engine", Used: 512 << 20},
	)
	m.Parked()
	b.Tick(context.Background())
	if got := b.Status().ParkedBytes; got != 18*GiB {
		t.Fatalf("parked bytes = %d MiB, want 18432 MiB (3 GiB measured + sglang's 15 GiB footprint)", got>>20)
	}
}

// An engine's next park costs what its last parked run measured holding,
// not its VRAM footprint.
func TestNextParkCostsTheLastMeasuredRAM(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 24*GiB, 0)
	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 2 * GiB, Shmem: 1 * GiB})
	first := warmLease(t, b, c, "comfyui", 17*GiB, 100, 101)
	first.Release()
	c.set()
	b.Tick(context.Background())

	b.cfg.ParkFloor = 4 * GiB
	b.cfg.MemAvailable = func() uint64 { return 10 * GiB }
	tree.Parents[201], tree.Parents[200] = 200, 1
	tree.Starts[200], tree.Starts[201] = 1, 1
	l := must(t, acquire(b, Request{Engine: "comfyui", Needs: 17 * GiB}))
	l.Attach(200)
	c.set(gpu.Proc{PID: 201, Name: "comfyui-engine", Used: 17 * GiB})
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park of a 17 GiB engine that last parked in 3 GiB, 10 GiB available, 4 GiB floor: %s", why)
	}
}

// Two engines parking at once do not both claim the same free RAM: a
// park still in flight has not landed in MemAvailable yet, so its cost
// counts against the next one until it is parked and measured.
func TestParkingLeaseCountsAgainstTheNextPark(t *testing.T) {
	tree := procs.Fake{
		Parents: map[int]int{101: 100, 100: 1, 103: 102, 102: 1},
		Starts:  map[int]uint64{100: 1, 101: 1, 102: 1, 103: 1},
	}
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	b.cfg.ParkFloor = 4 * GiB
	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 9 * GiB, Shmem: 1 * GiB})
	first := must(t, acquire(b, Request{Engine: "comfyui", Needs: 10 * GiB}))
	first.Attach(100)
	second := must(t, acquire(b, Request{Engine: "vllm", Needs: 10 * GiB}))
	second.Attach(102)
	c.set(
		gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 10 * GiB},
		gpu.Proc{PID: 103, Name: "vllm-engine", Used: 10 * GiB},
	)
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "whole", Priority: Foreground})
	pending(t, w)
	drained(t, first)
	drained(t, second)
	if ok, why := first.Park(); !ok {
		t.Fatalf("first park refused: %s", why)
	}

	ok, why := second.Park()
	if want := "park refused: needs 10.0 GiB, 2.0 GiB available above the floor"; ok || why != want {
		t.Fatalf("second park while the first is parking = %v, %q; want false, %q", ok, why, want)
	}

	c.set(
		gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 512 << 20},
		gpu.Proc{PID: 103, Name: "vllm-engine", Used: 10 * GiB},
	)
	first.Parked()
	b.Tick(context.Background())
	if ok, why := second.Park(); !ok {
		t.Fatalf("second park once the first is parked and measured: %s", why)
	}
}

// A parked engine's RAM moves a little on every tick. Its learned park
// cost is written once per park, so the footprint file is not rewritten
// every poll for as long as the engine stays parked.
func TestParkedRAMIsRecordedOncePerPark(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 24*GiB, 0)
	b.cfg.FootprintFile = filepath.Join(t.TempDir(), "footprints.json")
	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 2 * GiB, Shmem: 1 * GiB})
	warmLease(t, b, c, "comfyui", 17*GiB, 100, 101)
	b.persistFootprints()

	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 2*GiB + 4<<20, Shmem: 1 * GiB})
	b.Tick(context.Background())
	b.persistFootprints()

	data, err := os.ReadFile(b.cfg.FootprintFile)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]struct{ ParkedRAM uint64 }
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if got := saved["comfyui"].ParkedRAM; got != 3*GiB {
		t.Fatalf("saved park cost = %d MiB, want 3072 MiB (the first parked reading)", got>>20)
	}
	if got := b.Status().ParkedBytes; got != 3*GiB+4<<20 {
		t.Fatalf("parked bytes = %d MiB, want 3076 MiB (the live reading)", got>>20)
	}
}

// A park adds only what the run grows by while it parks: the RAM it held
// hot (a checkpointed engine's own shmem, for one) was already out of
// MemAvailable. So the next park costs parked minus hot, not the total.
func TestNextParkCostsWhatTheParkAdded(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 64*GiB, 0)
	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 3 * GiB, Shmem: 6 * GiB})
	first := must(t, acquire(b, Request{Engine: "ninfer", Needs: 23 * GiB}))
	first.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "ninfer-engine", Used: 23 * GiB})
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, first)
	if ok, why := first.Park(); !ok {
		t.Fatalf("first park refused: %s", why)
	}
	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 25 * GiB, Shmem: 6 * GiB})
	c.set(gpu.Proc{PID: 101, Name: "ninfer-engine", Used: 512 << 20})
	first.Parked()
	b.Tick(context.Background())
	must(t, w).Release()
	first.Release()
	c.set()
	b.Tick(context.Background())

	b.cfg.ParkFloor = 4 * GiB
	b.cfg.MemAvailable = func() uint64 { return 28 * GiB }
	tree.Parents[201], tree.Parents[200] = 200, 1
	tree.Starts[200], tree.Starts[201] = 1, 1
	l := must(t, acquire(b, Request{Engine: "ninfer", Needs: 23 * GiB}))
	l.Attach(200)
	c.set(gpu.Proc{PID: 201, Name: "ninfer-engine", Used: 23 * GiB})
	b.Tick(context.Background())
	w2 := acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w2)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park that adds 22 GiB, 28 GiB available, 4 GiB floor: %s", why)
	}
}

// Models in one group (every llama-swap model is in group llama-swap)
// park different amounts: what a small model's park added is not what
// the next model of the group costs.
func TestParkCostIsLearnedPerEngineNotPerGroup(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 64*GiB, 0)
	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 1 * GiB})
	small := must(t, acquire(b, Request{Engine: "small", Group: "llama-swap", Needs: 8 * GiB}))
	small.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "small-engine", Used: 8 * GiB})
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w)
	drained(t, small)
	if ok, why := small.Park(); !ok {
		t.Fatalf("small park refused: %s", why)
	}
	scopedRAM(b, 100, comfyScope, procs.Mem{Anon: 2 * GiB})
	c.set(gpu.Proc{PID: 101, Name: "small-engine", Used: 512 << 20})
	small.Parked()
	b.Tick(context.Background())
	must(t, w).Release()
	small.Release()
	c.set()
	b.Tick(context.Background())

	b.cfg.ParkFloor = 4 * GiB
	b.cfg.MemAvailable = func() uint64 { return 20 * GiB }
	tree.Parents[201], tree.Parents[200] = 200, 1
	tree.Starts[200], tree.Starts[201] = 1, 1
	big := must(t, acquire(b, Request{Engine: "big", Group: "llama-swap", Needs: 23 * GiB}))
	big.Attach(200)
	c.set(gpu.Proc{PID: 201, Name: "big-engine", Used: 23 * GiB})
	b.Tick(context.Background())
	w2 := acquire(b, Request{Engine: "next", Priority: Foreground, Needs: 20 * GiB})
	pending(t, w2)
	drained(t, big)
	ok, why := big.Park()
	if want := "park refused: needs 23.0 GiB, 16.0 GiB available above the floor"; ok || why != want {
		t.Fatalf("park of a 23 GiB model after a small one in its group added 1 GiB = %v, %q; want false, %q", ok, why, want)
	}
}

// Parks on two cards draw on one machine's RAM. A park in flight on gpu0
// has not landed in MemAvailable yet, so it counts against a park on gpu1
// as it would against one on its own card: the second is refused.
func TestParksOnTwoCardsShareTheMachinesRAM(t *testing.T) {
	ledger := &park.Ledger{}
	cardSetup := func(name string, root, eng int, engine string) (*Broker, *card, *Lease) {
		tree := procs.Fake{Parents: map[int]int{eng: root, root: 1}, Starts: map[int]uint64{root: 1, eng: 1}}
		b, c, _ := parkSetup(t, tree, 16*GiB, 0)
		b.cfg.ParkFloor, b.cfg.Card, b.cfg.Ledger = 4*GiB, name, ledger
		l := must(t, acquire(b, Request{Engine: engine, Needs: 10 * GiB}))
		l.Attach(root)
		c.set(gpu.Proc{PID: eng, Name: engine + "-engine", Used: 10 * GiB})
		b.Tick(context.Background())
		w := acquire(b, Request{Engine: "whole", Priority: Foreground})
		pending(t, w)
		drained(t, l)
		return b, c, l
	}
	_, _, first := cardSetup("gpu0", 100, 101, "comfyui")
	_, _, second := cardSetup("gpu1", 102, 103, "vllm")

	if ok, why := first.Park(); !ok {
		t.Fatalf("park on gpu0 refused: %s", why)
	}
	ok, why := second.Park()
	if want := "park refused: needs 10.0 GiB, 2.0 GiB available above the floor"; ok || why != want {
		t.Fatalf("park on gpu1 while gpu0's is in flight = %v, %q; want false, %q", ok, why, want)
	}
}

// A whole-machine engine (Strata: the card, 40 GiB of pinned RAM, the CPU
// and the disk) is never granted beside a parked engine. The parked lease
// is evicted first, so its residual leaves the card and its RAM copy leaves
// the machine before the whole-machine engine sizes itself.
func TestWholeMachineWaiterEvictsParked(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 16*GiB, 0)
	parked := warmLease(t, b, c, "comfyui", 8*GiB, 100, 101)
	c.set(gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 534 << 20})
	b.Tick(context.Background())

	strata := acquire(b, Request{Engine: "strata", Priority: Foreground, WholeMachine: true})
	pending(t, strata)
	if why := drained(t, parked); why != "strata (foreground) needs the card" {
		t.Fatalf("eviction drain reason %q", why)
	}
	parked.Release()
	c.set()
	b.Tick(context.Background())
	must(t, strata).Release()
}

// The engine a whole-machine waiter drains is stopped, not parked: its RAM
// copy would sit in the RAM the waiter is about to pin.
func TestWholeMachineWaiterRefusesThePark(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 48*GiB, 0)
	ninfer := must(t, acquire(b, Request{Engine: "ninfer", Needs: 22 * GiB}))
	ninfer.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "ninfer-engine", Used: 22 * GiB})
	b.Tick(context.Background())

	strata := acquire(b, Request{Engine: "strata", Priority: Foreground, WholeMachine: true})
	pending(t, strata)
	drained(t, ninfer)
	ok, why := ninfer.Park()
	if ok || why != "park refused: strata needs the whole machine" {
		t.Fatalf("park = %v %q, want the whole-machine refusal", ok, why)
	}

	// Without the whole-machine waiter the same drain parks.
	b2, c2, _ := parkSetup(t, tree, 48*GiB, 0)
	l := must(t, acquire(b2, Request{Engine: "ninfer", Needs: 22 * GiB}))
	l.Attach(100)
	c2.set(gpu.Proc{PID: 101, Name: "ninfer-engine", Used: 22 * GiB})
	b2.Tick(context.Background())
	pending(t, acquire(b2, Request{Engine: "llama", Priority: Foreground}))
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatalf("park without a whole-machine waiter refused: %s", why)
	}
}

// runOnce leases engine in group, measures it at used on the card, and frees
// it, so the broker has learned what one run of it holds.
func runOnce(t *testing.T, b *Broker, c *card, engine, group string, root, eng int, used uint64) {
	t.Helper()
	l := must(t, acquire(b, Request{Engine: engine, Group: group}))
	l.Attach(root)
	c.set(gpu.Proc{PID: eng, Name: engine, Used: used})
	b.Tick(context.Background())
	l.Release()
	c.set()
	b.Tick(context.Background())
}

// A whole-card waiter is granted beside a parked residual only when what it
// has held fits beside it. Dirk-27B holds 23.4 GiB of a 24 GiB card, so a
// grant beside a kept-up ComfyUI's 768 MiB context fails to load; it evicts
// the parked engine instead. A small model of the same llama-swap still goes
// beside it, and an engine never measured keeps today's grant.
func TestWholeCardWaiterBesideParkedOnlyWhenItFits(t *testing.T) {
	tree := procs.Fake{
		Parents: map[int]int{101: 100, 100: 1, 301: 300, 300: 1, 401: 400, 400: 1},
		Starts:  map[int]uint64{100: 1, 101: 1, 300: 1, 301: 1, 400: 1, 401: 1},
	}
	b, c, _ := parkSetup(t, tree, 32*GiB, 0)
	runOnce(t, b, c, "Dirk-27B", "llama-swap", 300, 301, 23*GiB+400<<20)
	runOnce(t, b, c, "small-8b", "llama-swap", 400, 401, 6*GiB)
	comfy := warmLease(t, b, c, "comfyui", 8*GiB, 100, 101)
	c.set(gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 768 << 20})
	b.Tick(context.Background())

	small := acquire(b, Request{Engine: "small-8b", Group: "llama-swap"})
	must(t, small).Release()
	b.Tick(context.Background())
	select {
	case why := <-comfy.Drains():
		t.Fatalf("a model that fits beside the residual evicted it: %q", why)
	default:
	}

	unknown := acquire(b, Request{Engine: "never-run"})
	must(t, unknown).Release()
	b.Tick(context.Background())

	dirk := acquire(b, Request{Engine: "Dirk-27B", Group: "llama-swap"})
	pending(t, dirk)
	if why := drained(t, comfy); !strings.Contains(why, "Dirk-27B") {
		t.Fatalf("eviction drain reason %q, want Dirk-27B's need", why)
	}
	comfy.Release()
	c.set()
	b.Tick(context.Background())
	must(t, dirk)
}

// Measured on aphotic (RTX 4090, 24564 MiB): Dirk-27B held 23710 MiB alone and
// served; beside a parked ComfyUI's 456 MiB it reached 24147 MiB on the card and
// died loading, though its peak plus the residual is 398 MiB under the total. A
// model that fills the card needs headroom past its steady peak while it loads.
func TestFillingModelKeepsLoadHeadroomBesideParked(t *testing.T) {
	tree := procs.Fake{
		Parents: map[int]int{101: 100, 100: 1, 301: 300, 300: 1},
		Starts:  map[int]uint64{100: 1, 101: 1, 300: 1, 301: 1},
	}
	b, c, _ := parkSetup(t, tree, 32*GiB, 0)
	c.total = 24564 << 20
	runOnce(t, b, c, "Dirk-27B", "llama-swap", 300, 301, 23710<<20)
	comfy := warmLease(t, b, c, "comfyui", 8*GiB, 100, 101)
	c.set(gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 456 << 20})
	b.Tick(context.Background())

	dirk := acquire(b, Request{Engine: "Dirk-27B", Group: "llama-swap"})
	pending(t, dirk)
	if why := drained(t, comfy); !strings.Contains(why, "Dirk-27B") {
		t.Fatalf("eviction drain reason %q", why)
	}
}

// The gateway probes a server that reports "not parked". An engine can
// answer the probe with its weights still in RAM, so another client must
// join a pending resume until the runner confirms that it is awake.
func TestResumeJoinsTheWakeUntilAwake(t *testing.T) {
	for _, when := range []string{"queued", "granted"} {
		t.Run(when, func(t *testing.T) {
			b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
			l := warmLease(t, b, c, "vllm", 8*GiB, 100, 101)
			game := must(t, acquire(b, Request{Engine: "game", Priority: Foreground}))
			wake, err := b.ResumeWithID("vllm", false)
			if err != nil || wake == 0 {
				t.Fatalf("wake = %d, err %v", wake, err)
			}
			join := func() {
				t.Helper()
				if id, err := b.ResumeWithID("vllm", false); err != nil || id != wake {
					t.Fatalf("second client got wake %d, err %v, want %d", id, err, wake)
				}
			}
			if when == "queued" {
				join()
				if q := b.Status().Waiting; len(q) != 1 || q[0].ID != l.ID() {
					t.Fatalf("want one wake, got %+v", q)
				}
			}
			game.Release()
			b.Tick(t.Context())
			select {
			case <-l.Resumed():
			case <-time.After(time.Second):
				t.Fatal("no wake")
			}
			if when == "granted" {
				join()
			}
			l.Awake()
			if err := b.Resume("vllm", false); !IsNotFound(err) {
				t.Fatalf("already awake: %v, want not parked", err)
			}
			select {
			case <-l.Resumed():
				t.Fatal("the runner got a second wake")
			default:
			}
			l.Release()
		})
	}
}

// The wake is still waiting for the card read, so it is not yet in the
// queue that a training clears. It must still hear the same refusal.
func TestTrainingCancelsResumeBeforeParkConfirmation(t *testing.T) {
	b, c, _ := parkSetup(t, parkTree(100, 101), 16*GiB, 0)
	l := must(t, acquire(b, Request{Engine: "comfyui", Needs: 8 * GiB}))
	l.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "comfyui", Used: 8 * GiB})
	b.Tick(t.Context())
	llm := acquireW(b, Request{Engine: "llm", Priority: Foreground})
	firstReason(t, llm)
	drained(t, l)
	if ok, why := l.Park(); !ok {
		t.Fatal(why)
	}
	id, err := b.ResumeWithID("comfyui", false)
	if err != nil || id == 0 {
		t.Fatal(err)
	}
	train := acquireW(b, Request{Engine: "train", Training: true})
	firstReason(t, train)
	if r := <-llm.ch; r.err == nil {
		t.Fatal("earlier request was granted")
	}
	wantWake(t, b, id, proto.EvRefused)
	l.Parked()
	c.set(gpu.Proc{PID: 101, Name: "comfyui", Used: 512 << 20})
	b.Tick(t.Context())
	must(t, train.ch).Release()
	b.Tick(t.Context())
	select {
	case <-l.Resumed():
		t.Fatal("a wake refused by training was granted")
	default:
	}
	if st := b.Status(); len(st.Waiting) != 0 || len(st.Leases) != 1 || st.Leases[0].State != "parked" {
		t.Fatalf("after training: leases %v waiting %v", st.Leases, st.Waiting)
	}
}

func wantWake(t *testing.T, b *Broker, id uint64, kind string) {
	t.Helper()
	evs, _, _ := b.Events(0, false)
	for _, ev := range evs {
		if ev.WakeID == id && ev.Kind == kind {
			return
		}
	}
	t.Fatalf("wake %d: no %s event", id, kind)
}

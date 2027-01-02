// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
)

// minClock is a pinned clock the test moves. The broker reads it on every
// now(); the test is the only writer and moves it through the atomic, so a
// broker goroutine and the test never race on the time.
type minClock struct{ at atomic.Int64 }

func (c *minClock) set(t time.Time) { c.at.Store(t.UnixNano()) }

func (c *minClock) now() time.Time { return time.Unix(0, c.at.Load()) }

func newMinClock(base time.Time) *minClock {
	c := &minClock{}
	c.set(base)
	return c
}

// turnBase is the pinned grant instant in the tests.
var turnBase = time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

// waitAcquire is acquire with a catcher for the wait reasons.
type waitAcquire struct {
	ch      chan result
	reasons chan string
}

func acquireW(b *Broker, r Request) *waitAcquire {
	w := &waitAcquire{ch: make(chan result, 1), reasons: make(chan string, 16)}
	go func() {
		l, err := b.Acquire(context.Background(), r, func(reason string) {
			select {
			case w.reasons <- reason:
			default:
			}
		})
		w.ch <- result{l, err}
	}()
	return w
}

func firstReason(t *testing.T, w *waitAcquire) string {
	t.Helper()
	select {
	case r := <-w.reasons:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("no wait reason arrived")
	}
	return ""
}

// startTurnBroker pins the broker to a clock at the base instant, before
// any goroutine reads it, and the caller moves the clock afterwards.
func startTurnBroker(t *testing.T, tree procs.Tree) (*Broker, *minClock) {
	t.Helper()
	b, _, _ := setup(t, tree)
	clk := newMinClock(turnBase)
	b.nowFn = clk.now
	return b, clk
}

// A minimum turn keeps the card against a waiter of the same priority: no
// drain goes out, and the waiter is told how much of the turn is left.
func TestMinTurnKeepsTheCardForAnEqualPriorityWaiter(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive, MinTurn: 5 * time.Minute}))
	clk.set(turnBase.Add(30 * time.Second))

	w := acquireW(b, Request{Engine: "strata", Priority: Interactive})
	pending(t, w.ch)
	select {
	case why := <-holderDrains(b, "comfyui"):
		t.Fatalf("the holder was drained inside its minimum turn: %s", why)
	default:
	}
	if got, want := firstReason(t, w), "next in line: comfyui has its minimum turn, 4m30s left"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

// A higher-priority request waits out the turn too; only a hold takes the
// card out before the turn ends.
func TestMinTurnKeepsTheCardForAHigherPriorityWaiter(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive, MinTurn: 5 * time.Minute}))
	clk.set(turnBase.Add(30 * time.Second))

	w := acquireW(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, w.ch)
	if got, want := firstReason(t, w), "next in line: comfyui has its minimum turn, 4m30s left"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

// A lower-priority request waits out the turn as well, as it waits out any
// higher-priority holder: it is blocked, never a drain victim.
func TestMinTurnKeepsTheCardForALowerPriorityWaiter(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive, MinTurn: 5 * time.Minute}))
	clk.set(turnBase.Add(30 * time.Second))

	w := acquireW(b, Request{Engine: "batchjob", Priority: Batch})
	pending(t, w.ch)
	select {
	case why := <-holderDrains(b, "comfyui"):
		t.Fatalf("the holder was drained inside its minimum turn: %s", why)
	default:
	}
	reason := firstReason(t, w)
	if !strings.Contains(reason, "held by comfyui") {
		t.Errorf("reason = %q, want the holder named", reason)
	}
}

// A hold takes the card out of a minimum turn at once: the holder is
// drained mid-turn, and the hold is granted when the card frees.
func TestHoldTakesTheCardOutOfAMinimumTurn(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	holder := must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive, MinTurn: 5 * time.Minute}))
	clk.set(turnBase.Add(30 * time.Second))

	ch := acquire(b, Request{Engine: "hold", Priority: Hold, Pinned: true})
	pending(t, ch)
	if why := drained(t, holder); !strings.Contains(why, "hold") {
		t.Fatalf("drain reason %q does not name the hold", why)
	}
	holder.Release()
	must(t, ch)
}

// When the turn ends the normal rules apply: the drain starts, and the
// waiter is granted only once the card shows the holder's memory gone.
func TestMinTurnEndsAndTheWaiterIsGrantedOnTheNormalDrain(t *testing.T) {
	b, c, _ := setup(t, procs.Map{101: 100})
	clk := newMinClock(turnBase)
	b.nowFn = clk.now

	holder := must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive, MinTurn: 5 * time.Minute}))
	holder.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "comfyui", Used: 20 << 30})
	b.Tick(context.Background())
	clk.set(turnBase.Add(30 * time.Second))

	w := acquireW(b, Request{Engine: "strata", Priority: Interactive})
	pending(t, w.ch)
	if got, want := firstReason(t, w), "next in line: comfyui has its minimum turn, 4m30s left"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}

	clk.set(turnBase.Add(5*time.Minute + 10*time.Second))
	b.Tick(context.Background())
	if why := drained(t, holder); !strings.Contains(why, "strata") {
		t.Fatalf("after the turn ends the holder is not drained for the waiter: %q", why)
	}
	holder.Release()
	pending(t, w.ch) // wrapper gone, memory not yet
	c.set()
	b.Tick(context.Background())
	must(t, w.ch)
}

// A lease with no minimum turn is drained at once, as before the feature.
func TestNoMinimumTurnDrainsAtOnce(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	holder := must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive}))

	w := acquireW(b, Request{Engine: "strata", Priority: Interactive})
	pending(t, w.ch)
	if why := drained(t, holder); !strings.Contains(why, "strata") {
		t.Fatalf("drain reason = %q", why)
	}
}

// The status carries the seconds of the turn a lease has left, and nothing
// for a lease with no turn.
func TestStatusCarriesTheRemainingTurn(t *testing.T) {
	b, clk := startTurnBroker(t, procs.Map{})
	holder := must(t, acquire(b, Request{Engine: "comfyui", Priority: Interactive, MinTurn: 5 * time.Minute}))
	clk.set(turnBase.Add(30 * time.Second))
	b.Tick(context.Background())

	st := b.Status()
	if len(st.Leases) != 1 || st.Leases[0].Engine != "comfyui" {
		t.Fatalf("leases = %+v", st.Leases)
	}
	if got := st.Leases[0].TurnS; got != 270 {
		t.Errorf("turn_s = %.1f, want 270 (4m30s left of the 5m turn)", got)
	}

	holder.Release()
	must(t, acquire(b, Request{Engine: "llama", Priority: Interactive}))
	st = b.Status()
	if st.Leases[0].TurnS != 0 {
		t.Errorf("turn_s = %.1f, want 0 for a lease with no turn", st.Leases[0].TurnS)
	}
}

// holderDrains exposes a holder's drain channel by engine, for the tests
// that hold on to nothing but the name.
func holderDrains(b *Broker, engine string) <-chan Drain {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range b.leases {
		if l.engine == engine {
			return l.drainCh
		}
	}
	return nil
}

// A re-attach after a daemon restart keeps the turn the engine was in: a
// deploy that restarts berthd must not hand every holder a fresh minimum turn.
func TestReattachKeepsTheTurnItWasIn(t *testing.T) {
	b, _, _ := setup(t, procs.Fake{Starts: map[int]uint64{100: 7}})
	clk := newMinClock(turnBase)
	b.nowFn = clk.now
	if _, err := b.Reattach(Request{Engine: "comfyui", Priority: Interactive, MinTurn: 5 * time.Minute, Held: 4 * time.Minute}, 100, 7); err != nil {
		t.Fatal(err)
	}
	clk.set(turnBase.Add(30 * time.Second))

	w := acquireW(b, Request{Engine: "strata", Priority: Interactive})
	pending(t, w.ch)
	if got, want := firstReason(t, w), "next in line: comfyui has its minimum turn, 30s left"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

// turnBusy is the engine reading a minimum-turn test sets: the watcher's
// answer for the llama-swap group, known and idle until the test says busy.
type turnBusy struct{ busy atomic.Bool }

func (r *turnBusy) read(key string) (bool, bool) { return r.busy.Load(), key == "llama-swap" }

func startBusyTurnBroker(t *testing.T, r *turnBusy) (*Broker, *minClock) {
	t.Helper()
	b, _ := jugglers(t, Config{JuggleWindow: -1, Busy: r.read})
	clk := newMinClock(turnBase)
	b.nowFn = clk.now
	return b, clk
}

// A lease whose engine was started by a probe and never served a request
// (seen up and idle since the grant) has no minimum turn to keep: a waiter
// takes the card at once instead of waiting out five minutes nobody uses.
func TestMinTurnNeedsARequestServed(t *testing.T) {
	r := &turnBusy{}
	b, clk := startBusyTurnBroker(t, r)
	holder := must(t, acquire(b, Request{Engine: "NInfer-Qwen3.8-27B", Group: "llama-swap", Priority: Foreground, MinTurn: 5 * time.Minute}))
	b.Tick(context.Background())
	clk.set(turnBase.Add(30 * time.Second))

	w := acquireW(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, w.ch)
	if why := drained(t, holder); !strings.Contains(why, "strata") {
		t.Fatalf("drain reason = %q, want the waiter named", why)
	}
}

// Once the engine has served a request its turn holds, through the idle
// gaps between requests.
func TestMinTurnHoldsAfterARequestServed(t *testing.T) {
	r := &turnBusy{}
	b, clk := startBusyTurnBroker(t, r)
	holder := must(t, acquire(b, Request{Engine: "NInfer-Qwen3.8-27B", Group: "llama-swap", Priority: Foreground, MinTurn: 5 * time.Minute}))
	b.Tick(context.Background())
	r.busy.Store(true)
	b.Tick(context.Background())
	r.busy.Store(false)
	b.Tick(context.Background())
	clk.set(turnBase.Add(30 * time.Second))

	w := acquireW(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, w.ch)
	notDrained(t, holder)
	if got, want := firstReason(t, w), "next in line: NInfer-Qwen3.8-27B has its minimum turn, 4m30s left"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

// An engine gets a new turn when it comes back from a park. A reading
// from the previous grant must neither cancel that turn nor keep an
// idle warm-up on the card.
func TestMinTurnStartsFreshOnResume(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		busyBefore, knownNow, skipTick bool
		wantSeconds                    float64
	}{
		{"idle-then-unknown", false, false, false, 270},
		{"busy-then-idle", true, true, false, 0},
		{"idle-before-poll", false, true, true, 270},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c, _ := parkSetup(t, parkTree(100, 101), 32*GiB, 0)
			clk := newMinClock(turnBase)
			b.nowFn = clk.now
			busy, known := tc.busyBefore, true
			b.cfg.Busy = func(key string) (bool, bool) { return busy, known && key == "chat" }
			chat := must(t, acquire(b, Request{Engine: "chat", Needs: 8 * GiB, MinTurn: 5 * time.Minute}))
			chat.Attach(100)
			c.set(gpu.Proc{PID: 101, Name: "chat", Used: 8 * GiB})
			b.Tick(t.Context())

			clk.set(turnBase.Add(6 * time.Minute))
			game := acquire(b, Request{Engine: "game", Priority: Foreground, Needs: 20 * GiB})
			drained(t, chat)
			if ok, why := chat.Park(); !ok {
				t.Fatal(why)
			}
			c.set(gpu.Proc{PID: 101, Name: "chat", Used: 512 << 20})
			chat.Parked()
			b.Tick(t.Context())
			must(t, game).Release()
			b.Tick(t.Context())

			busy, known = false, tc.knownNow
			if err := b.Resume("chat", false); err != nil {
				t.Fatal(err)
			}
			c.set(gpu.Proc{PID: 101, Name: "chat", Used: 8 * GiB})
			if !tc.skipTick {
				b.Tick(t.Context())
			}
			clk.set(clk.now().Add(30 * time.Second))
			if got := leaseRow(t, b, "chat").TurnS; got != tc.wantSeconds {
				t.Errorf("turn after resume = %.0fs, want %.0fs", got, tc.wantSeconds)
			}
			next := acquireW(b, Request{Engine: "render", Priority: Foreground, Needs: 20 * GiB})
			why := firstReason(t, next)
			if strings.Contains(why, "minimum turn") != (tc.wantSeconds > 0) {
				t.Errorf("wait after resume: %s", why)
			}
			chat.Release()
			c.set()
			b.Tick(t.Context())
			must(t, next.ch).Release()
		})
	}
}

// A request can start and finish between device ticks. A waiter that
// arrives during the request sees a newer engine reading than the tick.
func TestMinTurnChecksActivityWhenAWaiterArrives(t *testing.T) {
	for _, tc := range []struct{ before, during string }{
		{"idle", "busy"},
		{"idle", "unknown"},
		{"unknown", "busy"},
	} {
		t.Run(tc.before+"-"+tc.during, func(t *testing.T) {
			var activity atomic.Value
			activity.Store(tc.before)
			b, _ := jugglers(t, Config{Busy: func(string) (bool, bool) {
				current := activity.Load().(string)
				return current == "busy", current != "unknown"
			}})
			clk := newMinClock(turnBase)
			b.nowFn = clk.now
			holder := must(t, acquire(b, Request{Engine: "chat", Priority: Interactive, MinTurn: 5 * time.Minute}))
			b.Tick(t.Context())
			clk.set(turnBase.Add(30 * time.Second))
			activity.Store(tc.during)
			w := acquireW(b, Request{Engine: "image", Priority: Foreground})
			if why := firstReason(t, w); !strings.Contains(why, "minimum turn, 4m30s left") {
				t.Errorf("waiter heard %q", why)
			}
			select {
			case <-holder.Drains():
				t.Error("drained on an old idle reading")
			default:
			}

			activity.Store("idle")
			b.Tick(t.Context())
			// A known request protects the gap after it. Losing a reading
			// alone does not buy a full turn.
			if kept := b.Status().Leases[0].TurnS > 0; kept != (tc.during == "busy") {
				t.Errorf("kept turn after %s = %t", tc.during, kept)
			}
			holder.Release()
			b.Tick(t.Context())
			must(t, w.ch).Release()
		})
	}
}

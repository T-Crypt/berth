// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

func jugglers(t *testing.T, cfg Config) (*Broker, *card) {
	t.Helper()
	c := &card{total: 24 * GiB}
	cfg.ReleaseGrace, cfg.DefaultWait = time.Hour, 2*time.Second
	cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	b := New(cfg, c, procs.Map{})
	b.Tick(context.Background())
	return b, c
}

// notDrained is the opposite of drained: the holder keeps the card.
func notDrained(t *testing.T, l *Lease) {
	t.Helper()
	select {
	case why := <-l.Drains():
		t.Fatalf("holder was drained: %s", why)
	case <-time.After(100 * time.Millisecond):
	}
}

func juggleEvents(b *Broker) []string {
	evs, _, _ := b.Events(0, false)
	var out []string
	for _, e := range evs {
		if e.Kind == proto.EvJuggle {
			out = append(out, e.Detail)
		}
	}
	return out
}

// The flip from the 2026-10-12 switch test: Strata is still loading when
// NInfer is asked for. The order puts llama-swap first, so Strata is drained
// once, and Strata asking again inside the window waits instead of draining
// NInfer back.
func TestJuggleOrderStopsTheFlip(t *testing.T) {
	b, _ := jugglers(t, Config{Order: []string{"llama-swap", "strata"}})
	strata := must(t, acquire(b, Request{Engine: "strata", Priority: Foreground}))

	ninfer := acquire(b, Request{Engine: "NInfer-Qwen3.8-27B", Group: "llama-swap", Priority: Foreground})
	pending(t, ninfer)
	drained(t, strata)
	strata.Release()
	b.Tick(context.Background())
	n := must(t, ninfer)

	again := acquire(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, again)
	notDrained(t, n)
	if c := b.Status().Counters.JugglesStopped; c != 1 {
		t.Fatalf("juggles stopped = %d, want 1", c)
	}
	if evs := juggleEvents(b); len(evs) != 1 || !strings.Contains(evs[0], "llama-swap takes the card from strata") {
		t.Fatalf("juggle events = %q", evs)
	}
	n.Release()
	b.Tick(context.Background())
	must(t, again).Release()
}

// The holder outranks the waiter: it keeps the card and the waiter is told why,
// and it gets the card when the holder lets go.
func TestJuggleHolderKeepsTheCard(t *testing.T) {
	b, _ := jugglers(t, Config{Order: []string{"llama-swap", "strata"}})
	ninfer := must(t, acquire(b, Request{Engine: "NInfer-Qwen3.8-27B", Group: "llama-swap", Priority: Foreground}))
	strata := acquire(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, strata)
	notDrained(t, ninfer)
	st := b.Status()
	if len(st.Waiting) != 1 {
		t.Fatalf("waiting = %+v", st.Waiting)
	}
	evs, _, _ := b.Events(0, false)
	var told string
	for _, e := range evs {
		if e.Kind == proto.EvWaiting && e.Engine == "strata" {
			told = e.Detail
		}
	}
	if !strings.Contains(told, "juggle: llama-swap keeps the card over strata (order: llama-swap > strata)") {
		t.Fatalf("strata was told %q", told)
	}
	ninfer.Release()
	b.Tick(context.Background())
	must(t, strata).Release()
}

// A waiter that lost keeps waiting after the window: the verdict does not
// expire into a flip while the same request is still asking.
func TestJuggleLoserDoesNotDrainAfterTheWindow(t *testing.T) {
	b, _ := jugglers(t, Config{Order: []string{"llama-swap"}, JuggleWindow: 50 * time.Millisecond})
	ninfer := must(t, acquire(b, Request{Engine: "ninfer", Group: "llama-swap", Priority: Foreground}))
	strata := acquire(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, strata)
	time.Sleep(100 * time.Millisecond)
	b.Tick(context.Background())
	notDrained(t, ninfer)
	ninfer.Release()
	b.Tick(context.Background())
	must(t, strata).Release()
}

// Two busy leases can each beat the same waiter. The second decision
// must not erase the first, even when both winners are in the same group.
func TestEachJuggleWinnerKeepsItsLease(t *testing.T) {
	for _, mode := range []string{"queued", "retry"} {
		t.Run(mode, func(t *testing.T) {
			r := &turnBusy{}
			b, _ := jugglers(t, Config{Order: []string{"llama-swap", "image"}, Busy: r.read, JuggleWindow: time.Minute})
			clk := newMinClock(turnBase)
			b.nowFn = clk.now
			model := func(name string) *Lease {
				return must(t, acquire(b, Request{Engine: name, Group: "llama-swap", Priority: Foreground, Needs: 8 * GiB}))
			}
			one, two := model("one"), model("two")
			r.busy.Store(true)
			req := Request{Engine: "image", Priority: Foreground, Needs: 24 * GiB}
			var w *waitAcquire
			if mode == "queued" {
				w = acquireW(b, req)
				firstReason(t, w)
				b.Tick(t.Context())
				if n := b.Status().Counters.JugglesStopped; n != 2 {
					t.Errorf("same waiter counted %d juggles, want 2", n)
				}
				clk.set(turnBase.Add(2 * time.Minute))
			} else {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				_, err := b.Acquire(ctx, req, func(string) { cancel() })
				if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), context.Canceled.Error()) {
					t.Fatalf("canceling the loser: %v", err)
				}
				r.busy.Store(false)
			}
			two.Release()
			b.Tick(t.Context())
			if mode == "retry" {
				w = acquireW(b, req)
				firstReason(t, w)
			}
			if chatDrained(one) {
				t.Error("a losing request drained the first winner")
			}
			one.Release()
			b.Tick(t.Context())
			must(t, w.ch).Release()
		})
	}
}

// Outside the window it is a switch, not a juggle: last switch wins.
func TestSwitchOutsideTheWindowDrains(t *testing.T) {
	b, _ := jugglers(t, Config{Order: []string{"llama-swap"}, JuggleWindow: 50 * time.Millisecond})
	ninfer := must(t, acquire(b, Request{Engine: "ninfer", Group: "llama-swap", Priority: Foreground}))
	time.Sleep(80 * time.Millisecond)
	strata := acquire(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, strata)
	drained(t, ninfer)
	if c := b.Status().Counters.JugglesStopped; c != 0 {
		t.Fatalf("a plain switch counted as a juggle (%d)", c)
	}
	ninfer.Release()
	b.Tick(context.Background())
	must(t, strata).Release()
}

// An idle holder is not in a juggle: nobody loses a request, so the card goes
// to the newcomer at once, whatever the order says. Chat -> image -> chat.
func TestIdleHolderHandsOver(t *testing.T) {
	busy := func(k string) (bool, bool) { return false, true }
	b, _ := jugglers(t, Config{Order: []string{"llama-swap", "comfyui"}, Busy: busy})
	ninfer := must(t, acquire(b, Request{Engine: "ninfer", Group: "llama-swap", Priority: Foreground}))
	comfy := acquire(b, Request{Engine: "comfyui", Priority: Foreground})
	pending(t, comfy)
	drained(t, ninfer)
	ninfer.Release()
	b.Tick(context.Background())
	must(t, comfy).Release()
}

// An image job needs the space held by a batch embedder. Chat keeps
// serving alongside it, so neither engine should lose a juggle to the other.
func TestDrainingAnotherHolderDoesNotDecideAJuggle(t *testing.T) {
	r := &turnBusy{}
	r.busy.Store(true)
	b, _ := jugglers(t, Config{Order: []string{"llama-swap", "image"}, Busy: r.read})
	b.nowFn = newMinClock(turnBase).now
	chat := must(t, acquire(b, Request{Engine: "chat", Group: "llama-swap", Priority: Interactive, Needs: 8 * GiB}))
	embed := must(t, acquire(b, Request{Engine: "embed", Priority: Batch, Needs: 8 * GiB}))
	image := acquire(b, Request{Engine: "image", Priority: Interactive, Needs: 12 * GiB})
	drained(t, embed)
	embed.Release()
	b.Tick(t.Context())
	other := must(t, image)
	if chatDrained(chat) || b.Status().Counters.JugglesStopped != 0 {
		t.Errorf("expected only embed to give way, juggles: %v", juggleEvents(b))
	}
	other.Release()
	b.Tick(t.Context())
	r.busy.Store(false)
	larger := acquireW(b, Request{Engine: "image", Priority: Interactive, Needs: 20 * GiB})
	why := firstReason(t, larger)
	if !chatDrained(chat) {
		t.Errorf("idle chat should yield to the larger image: %s", why)
	}
	chat.Release()
	b.Tick(t.Context())
	must(t, larger.ch).Release()
}

// With 8 GiB pinned, draining the busy chat model cannot make room for
// the job. It is an idle handoff by the time the pinned lease finishes.
func TestJuggleWaitsUntilADrainCanHelp(t *testing.T) {
	r := &turnBusy{}
	r.busy.Store(true)
	b, _ := jugglers(t, Config{Order: []string{"llama-swap", "image"}, Busy: r.read})
	b.nowFn = newMinClock(turnBase).now
	chat := must(t, acquire(b, Request{Engine: "chat", Group: "llama-swap", Priority: Interactive, Needs: 8 * GiB}))
	pin := must(t, acquire(b, Request{Engine: "batch", Priority: Batch, Pinned: true, Needs: 8 * GiB}))
	image := acquireW(b, Request{Engine: "image", Priority: Interactive, Needs: 24 * GiB})
	why := firstReason(t, image)
	if !strings.Contains(why, "pinned") || strings.Contains(why, "juggle:") || len(juggleEvents(b)) != 0 {
		t.Errorf("expected to wait only for the pinned lease: %s", why)
	}
	r.busy.Store(false)
	pin.Release()
	b.Tick(t.Context())
	if !chatDrained(chat) {
		t.Error("idle chat should yield after the pinned lease finishes")
	}
	chat.Release()
	b.Tick(t.Context())
	must(t, image.ch).Release()
}

// A busy holder (a ComfyUI job running) is in a juggle; unknown counts as busy.
func TestBusyHolderJuggles(t *testing.T) {
	for _, busy := range []func(string) (bool, bool){
		func(string) (bool, bool) { return true, true },
		func(string) (bool, bool) { return false, false },
	} {
		b, _ := jugglers(t, Config{Order: []string{"comfyui", "llama-swap"}, Busy: busy})
		comfy := must(t, acquire(b, Request{Engine: "comfyui", Priority: Foreground}))
		ninfer := acquire(b, Request{Engine: "ninfer", Group: "llama-swap", Priority: Foreground})
		pending(t, ninfer)
		notDrained(t, comfy)
		comfy.Release()
		b.Tick(context.Background())
		must(t, ninfer).Release()
	}
}

// With no order, the engine with more card-hours in the last 7 days wins;
// a tie leaves the holder in place.
func TestJuggleUsageRanking(t *testing.T) {
	b, _ := jugglers(t, Config{})
	today := day(time.Now())
	b.mu.Lock()
	b.usage[today] = map[string]float64{"strata": 3 * 3600, "llama-swap": 1 * 3600}
	b.mu.Unlock()
	ninfer := must(t, acquire(b, Request{Engine: "ninfer", Group: "llama-swap", Priority: Foreground}))
	strata := acquire(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, strata)
	if why := drained(t, ninfer); !strings.Contains(why, "strata") {
		t.Fatalf("drain reason %q", why)
	}
	if evs := juggleEvents(b); len(evs) != 1 || !strings.Contains(evs[0], "usage: strata 3.0 h vs llama-swap 1.0 h") {
		t.Fatalf("juggle events = %q", evs)
	}
	ninfer.Release()
	b.Tick(context.Background())
	must(t, strata).Release()

	tie, _ := jugglers(t, Config{})
	a := must(t, acquire(tie, Request{Engine: "a", Priority: Foreground}))
	w := acquire(tie, Request{Engine: "b", Priority: Foreground})
	pending(t, w)
	notDrained(t, a)
	a.Release()
	tie.Tick(context.Background())
	must(t, w).Release()
}

// Card-hours accrue per group while a lease holds the card and survive a
// restart through the usage file; the ranking in status follows them.
func TestUsageAccruesAndPersists(t *testing.T) {
	file := filepath.Join(t.TempDir(), "usage.json")
	b, _ := jugglers(t, Config{UsageFile: file, Poll: time.Second})
	l := must(t, acquire(b, Request{Engine: "ninfer", Group: "llama-swap"}))
	b.Tick(context.Background())
	b.mu.Lock()
	b.usageAt = time.Now().Add(-5 * time.Second) // pretend the last tick was 5 s ago
	b.mu.Unlock()
	b.Tick(context.Background())
	l.Release()
	b.persistUsage(time.Now(), true)

	b2, _ := jugglers(t, Config{UsageFile: file})
	b2.mu.Lock()
	secs := b2.usage[day(time.Now())]["llama-swap"]
	b2.mu.Unlock()
	if secs < 4 || secs > 7 {
		t.Fatalf("restored usage = %.1f s, want about 5", secs)
	}
	ps := b2.Status().Priority
	if ps == nil || ps.Source != "usage" || len(ps.Engines) != 1 || ps.Engines[0].Engine != "llama-swap" || ps.Engines[0].Rank != 1 {
		t.Fatalf("priority status = %+v", ps)
	}
}

// A long gap between ticks (a suspended machine) is not credited.
func TestUsageSkipsGaps(t *testing.T) {
	b, _ := jugglers(t, Config{Poll: time.Second})
	must(t, acquire(b, Request{Engine: "x"}))
	b.mu.Lock()
	b.usageAt = time.Now().Add(-time.Hour)
	b.mu.Unlock()
	b.Tick(context.Background())
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.usage[day(time.Now())]["x"]; s != 0 {
		t.Fatalf("an hour-long gap was credited: %.0f s", s)
	}
}

// Two leases of one engine are not a juggle: the second waits for the
// first with no verdict and no count (on aphotic: "juggle: comfyui keeps
// the card over comfyui (a tie)").
func TestSameEngineIsNotAJuggle(t *testing.T) {
	b, _, _ := setup(t, procs.Map{})
	b.cfg.JuggleWindow = time.Minute
	first := must(t, acquire(b, Request{Engine: "comfyui", Priority: Foreground}))
	defer first.Release()
	second := acquire(b, Request{Engine: "comfyui", Priority: Foreground})
	pending(t, second)
	b.Tick(context.Background())

	st := b.Status()
	if st.Counters.JugglesStopped != 0 {
		t.Fatalf("juggles stopped = %d, want 0", st.Counters.JugglesStopped)
	}
	if len(st.Waiting) != 1 || strings.Contains(lastWaiting(b), "juggle") {
		t.Fatalf("waiting = %+v (%q), want the second lease waiting without a juggle", st.Waiting, lastWaiting(b))
	}
}

// jugglingBroker ranks llama-swap first and decides juggles for a minute,
// with no engine reader: a fresh holder is neither busy nor idle.
func jugglingBroker(t *testing.T) *Broker {
	t.Helper()
	b, _, _ := setup(t, procs.Map{})
	b.cfg.JuggleWindow = time.Minute
	b.cfg.Order = []string{"llama-swap", "comfyui"}
	return b
}

// A person's switch is the last switch: it drains a fresh holder the order
// ranks first instead of losing the juggle.
func TestPersonsSwitchWinsAJuggle(t *testing.T) {
	b := jugglingBroker(t)
	chat := must(t, acquire(b, Request{Engine: "llama-swap", Priority: Foreground}))
	w := acquire(b, Request{Engine: "comfyui", Priority: Foreground, Switched: true})
	drained(t, chat)
	chat.Release()
	must(t, w).Release()
	if c := b.Status().Counters; c.JugglesStopped != 0 {
		t.Fatalf("juggles stopped = %d, want 0", c.JugglesStopped)
	}
}

// Inside the window, a holder a person switched to keeps the card from a
// request no person made, even one the order ranks first and even when the
// holder reads idle (ComfyUI just launched, nothing submitted yet).
func TestSwitchedHolderKeepsTheCardInTheWindow(t *testing.T) {
	b := jugglingBroker(t)
	b.cfg.Busy = func(string) (bool, bool) { return false, true }
	comfy := must(t, acquire(b, Request{Engine: "comfyui", Priority: Foreground, Switched: true}))
	defer comfy.Release()
	w := acquire(b, Request{Engine: "llama-swap", Priority: Foreground})
	pending(t, w)
	b.Tick(context.Background())
	if why := lastWaiting(b); !strings.Contains(why, "comfyui was switched to by hand") {
		t.Fatalf("wait reason = %q", why)
	}
	if c := b.Status().Counters; c.JugglesStopped != 0 || c.Drains != 0 {
		t.Fatalf("counters = %+v, want no juggle and no drain", c)
	}
}

// An engine that lost a juggle earlier does not make a person's later
// switch to it lose too (on aphotic comfyui-5 inherited comfyui-2's loss
// and waited nine minutes behind an idle llama-swap).
func TestSwitchOutlivesAnEarlierJuggleLoss(t *testing.T) {
	b := jugglingBroker(t)
	chat := must(t, acquire(b, Request{Engine: "llama-swap", Priority: Foreground}))
	lost := acquire(b, Request{Engine: "comfyui", Priority: Foreground, Wait: 200 * time.Millisecond})
	if r := <-lost; r.err == nil {
		t.Fatal("the unswitched request won the juggle")
	}
	w := acquire(b, Request{Engine: "comfyui", Priority: Foreground, Switched: true})
	drained(t, chat)
	chat.Release()
	must(t, w).Release()
}

// A person who switches to an engine whose start already lost a juggle
// wins it: the queued lease becomes the last switch and drains the holder,
// where it waited until the holder let go (llama-swap's ttl, 300 s here).
func TestSwitchWinsAQueuedJuggleLoser(t *testing.T) {
	b, _ := jugglers(t, Config{Order: []string{"llama-swap", "strata"}})
	strata := must(t, acquire(b, Request{Engine: "strata", Priority: Foreground}))
	ninfer := acquire(b, Request{Engine: "NInfer-Qwen3.8-27B", Group: "llama-swap", Priority: Foreground})
	pending(t, ninfer)
	drained(t, strata)
	strata.Release()
	b.Tick(context.Background())
	n := must(t, ninfer)

	again := acquire(b, Request{Engine: "strata", Priority: Foreground})
	pending(t, again)
	notDrained(t, n)
	if err := b.Switch("strata"); err != nil {
		t.Fatalf("switch: %v", err)
	}
	if why := drained(t, n); why != "strata (foreground) needs the card" {
		t.Fatalf("drain reason %q", why)
	}
	n.Release()
	b.Tick(context.Background())
	must(t, again).Release()

	if err := b.Switch("comfyui"); !IsNotFound(err) || err.Error() != "comfyui has no queued lease" {
		t.Fatalf("switch with nothing queued = %v", err)
	}
}

// A cached idle reading is still current for a general query, but it
// cannot justify draining an engine whose turn has only just begun.
func TestHandoffWaitsForThisGrant(t *testing.T) {
	for _, tc := range []struct {
		name            string
		minTurn, window time.Duration
	}{
		{"minimum-turn", time.Minute, -1},
		{"equal-priority", 0, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := jugglers(t, Config{
				Order: []string{"swap", "image"}, JuggleWindow: tc.window,
				Busy: func(string) (bool, bool) { return false, true },
				BusySince: func(key string, since time.Time) (bool, bool) {
					if key != "swap" || !since.Equal(turnBase) {
						t.Errorf("activity key=%q since=%v", key, since)
					}
					return false, false
				},
			})
			b.nowFn = newMinClock(turnBase).now
			holder := must(t, acquire(b, Request{Engine: "chat", Group: "swap", Priority: Foreground, MinTurn: tc.minTurn}))
			b.Tick(t.Context())
			waiter := acquire(b, Request{Engine: "image", Priority: Foreground})
			pending(t, waiter)
			notDrained(t, holder)
			holder.Release()
			b.Tick(t.Context())
			must(t, waiter).Release()
		})
	}
}

// A hand switch can find the queued start on a free card. It still needs
// to win the juggle on the other card, even if that share is yet to join.
func TestSwitchReachesEveryShare(t *testing.T) {
	for _, when := range []string{"queued", "joining"} {
		t.Run(when, func(t *testing.T) {
			bs := node(t, "gpu0", "gpu1")
			bs[1].cfg.JuggleWindow = time.Minute
			bs[1].cfg.Order = []string{"chat", "images"}
			holder := must(t, acquire(bs[1], Request{Engine: "chat", Priority: Foreground}))
			switchToImages := func() {
				if err := bs[0].Switch("images"); err != nil {
					t.Fatal(err)
				}
			}
			if when == "joining" {
				t.Cleanup(func() { shareQueued = nil })
				shareQueued = func(_, card string) {
					if card == "gpu0" {
						switchToImages()
					}
				}
			}
			r := Request{Engine: "render", Group: "images", Priority: Foreground}
			checked := false
			ls, err := AcquireAll(t.Context(), bs, nil, r, func(string) {
				if checked {
					return
				}
				checked = true
				if when == "queued" {
					switchToImages()
				}
				select {
				case <-holder.Drains():
				default:
					t.Error("switch on gpu0 did not drain chat on gpu1")
				}
				holder.Release()
				tickAll(bs)
			})
			if err != nil || !checked || len(ls) != 2 {
				t.Fatalf("waited %t, got %d shares, %v", checked, len(ls), err)
			}
			for _, l := range ls {
				l.Release()
			}
		})
	}
}

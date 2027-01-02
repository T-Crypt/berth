// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// Lends, driven through the lease table and the fake card: a sized waiter
// granted beside a whole-card holder that lends the shortfall, the driver read
// that confirms it (rule 1), the fall back to a drain when the lend fails or
// never lands (rule 4), the take-back once the borrower's memory is gone and
// the retry after a refusal (rule 2), and the holders that are never asked at
// all. The engine's call is the runner's; these tests answer as a runner
// would, through the same exported methods the daemon drives.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/lend"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

// lending setup: a whole-card holder with lend calls, serving 22 GiB of a
// 24 GiB card, and a foreground waiter for 4 GiB that does not fit.
func lendTree(holder, holderProc, borrow, borrowProc int) procs.Fake {
	return procs.Fake{
		Parents: map[int]int{holderProc: holder, borrowProc: borrow, holder: 1, borrow: 1},
		Starts:  map[int]uint64{holder: 10, holderProc: 11, borrow: 20, borrowProc: 21},
	}
}

// serving takes a lease through its grant and the card read that measures its
// footprint.
func serving(t *testing.T, b *Broker, c *card, engine string, pid, proc int, used uint64) *Lease {
	t.Helper()
	l := must(t, acquire(b, Request{Engine: engine, Lend: true}))
	l.Attach(pid)
	c.set(gpu.Proc{PID: proc, Name: engine, Used: used})
	b.Tick(context.Background())
	return l
}

// takeLend waits for the broker's lend ask on a lease.
func takeLend(t *testing.T, l *Lease) LendAsk {
	t.Helper()
	select {
	case <-l.Lends():
		if ask := l.TakeLend(); ask != nil {
			return *ask
		}
	case <-time.After(time.Second):
	}
	t.Fatalf("%s was never asked to lend (last wait: %q)", l.l.engine, lastWaiting(l.b))
	return LendAsk{}
}

// takeReturn waits for the broker's take-back ask on a lease.
func takeReturn(t *testing.T, l *Lease) ReturnAsk {
	t.Helper()
	select {
	case <-l.Returns():
		if ask := l.TakeReturn(); ask != nil {
			return *ask
		}
	case <-time.After(time.Second):
	}
	t.Fatalf("%s was never asked to take a lend back", l.l.engine)
	return ReturnAsk{}
}

// noDrain fails when the lease is asked to drain: a lending holder keeps
// serving, and a lend that is open is not its way out.
func noDrain(t *testing.T, l *Lease) {
	t.Helper()
	select {
	case why := <-l.Drains():
		t.Fatalf("%s was asked to drain: %s", l.l.engine, why)
	case <-time.After(50 * time.Millisecond):
	}
}

// event is the newest event of one kind, and fails the test when none names
// it.
func event(t *testing.T, b *Broker, kind string) proto.Event {
	t.Helper()
	evs, _, _ := b.Events(0, false)
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == kind {
			return evs[i]
		}
	}
	t.Fatalf("no %s event in %v", kind, evs)
	return proto.Event{}
}

// statusOf is one lease's row in the broker's view.
func statusOf(t *testing.T, b *Broker, engine string) proto.Lease {
	t.Helper()
	for _, l := range b.Status().Leases {
		if l.Engine == engine {
			return l
		}
	}
	t.Fatalf("no lease for %s in status", engine)
	return proto.Lease{}
}

// A sized waiter that does not fit beside a whole-card holder is granted the
// shortfall from it: the ask names the shortfall, the grant waits for a card
// read newer than the engine's answer, and the holder is never drained.
func TestSizedWaiterIsGrantedByALend(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	b.cardAddr = "0000:09:00.0" // the address --gpu would have named
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)

	w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB})
	pending(t, w)

	// The card has 2 GiB free and the waiter needs 4, so the shortfall is 4.
	if got, want := takeLend(t, holder), (LendAsk{MiB: 4096, FreeMiB: 2048, GPU: "0000:09:00.0"}); got != want {
		t.Fatalf("lend ask = %+v, want %+v", got, want)
	}
	if got := event(t, b, proto.EvLending); got.Bytes != 4*GiB ||
		got.Detail != "strata lends 4096 MiB to ninfer" {
		t.Fatalf("lending event = %+v", got)
	}
	noDrain(t, holder)

	// The engine's word is not a grant: the waiter stays queued on a card
	// that still reads 22 GiB held (rule 1).
	holder.Lent("t1", 4<<30)
	b.Tick(context.Background())
	pending(t, w)
	if why := lastWaiting(b); !strings.Contains(why, "waiting for strata to lend 4096 MiB") {
		t.Fatalf("wait reason = %q", why)
	}

	// The holder shrank its cache, and the next read shows the memory free.
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB})
	b.Tick(context.Background())
	borrower := granted(t, b, "ninfer", w)
	if got := event(t, b, proto.EvLent); got.Bytes != 4<<30 ||
		got.Detail != "strata lent 4096 MiB to ninfer; the card shows it free" {
		t.Fatalf("lent event = %+v", got)
	}
	noDrain(t, holder)
	if got := statusOf(t, b, "strata"); got.State != "active" {
		t.Fatalf("holder state = %s, want active: a lending engine keeps serving", got.State)
	}

	// The borrower runs beside it, and what the holder still counts against
	// the card is what the driver measures under it.
	borrower.Attach(200)
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB}, gpu.Proc{PID: 201, Name: "ninfer", Used: 4 * GiB})
	b.Tick(context.Background())
	if got := statusOf(t, b, "strata"); got.State != "active" || got.Used != 18*GiB {
		t.Fatalf("holder row = %+v, want active and holding 18 GiB", got)
	}
}

// The chat model currently uses only 1 GiB of its 8 GiB lease. The
// driver's free reading includes the rest of its budget, so it can look
// large enough even before the embedder has returned any memory.
func TestLendWaitsForRoomBesideAnotherLease(t *testing.T) {
	tree := lendTree(100, 101, 200, 201)
	tree.Starts[300], tree.Parents[300] = 30, 1
	b, c, _ := setup(t, tree)
	chat := must(t, acquire(b, Request{Engine: "chat", Priority: Interactive, Needs: 8 * GiB}))
	defer chat.Release()
	chat.Attach(300)
	embed := must(t, acquire(b, Request{Engine: "embed", Priority: Batch, Needs: 8 * GiB, Lend: true}))
	defer embed.Release()
	embed.Attach(100)
	peer := gpu.Proc{PID: 300, Name: "chat", Used: GiB}
	lender := gpu.Proc{PID: 101, Name: "embed", Used: 8 * GiB}
	c.set(peer, lender)
	b.Tick(t.Context())

	w := acquire(b, Request{Engine: "image", Priority: Foreground, Needs: 12 * GiB})
	if got := takeLend(t, embed); got.MiB != 4096 || got.FreeMiB != 15*1024 {
		t.Fatalf("unexpected shortfall: %+v", got)
	}
	embed.Lent("t1", 4*GiB)
	b.Tick(t.Context()) // still 15 GiB physically free, only 8 GiB available
	if chatDrained(embed) {
		t.Fatal("embedder drained before the lend grace elapsed")
	}
	if len(b.Status().Waiting) != 1 {
		t.Fatal("borrower did not wait for the lend")
	}

	lender.Used = 4 * GiB
	c.set(peer, lender)
	b.Tick(t.Context())
	image := must(t, w)
	image.Release()
	b.Tick(t.Context())
	if ask := takeReturn(t, embed); ask.ID != "t1" {
		t.Fatalf("return = %+v", ask)
	}
	embed.Returned("t1")
}

// A whole-card holder counts what the card can hand out, not its total: the
// baseline (a display, a driver's own memory) was never the holder's. Counted
// at the total, the baseline sat inside the holder and was taken off the card
// again, so a confirmed lend left the waiter short by it and the holder was
// drained, and the take-back never fit. Seen on #189 with a 121 MiB baseline.
func TestLendOnACardWithABaseline(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "maya", 100, 101, 22*GiB)
	c.used = 22*GiB + 512*gpu.MiB // 512 MiB that no process holds
	b.Tick(context.Background())

	w := acquire(b, Request{Engine: "voice", Priority: Foreground, Needs: 4 * GiB})
	pending(t, w)

	if got, want := takeLend(t, holder), (LendAsk{MiB: 4096, FreeMiB: 1536}); got != want {
		t.Fatalf("lend ask = %+v, want %+v", got, want)
	}

	holder.Lent("t1", 4*GiB)
	c.used = 18*GiB + 512*gpu.MiB
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 18 * GiB})
	b.Tick(context.Background())
	borrower := granted(t, b, "voice", w)
	noDrain(t, holder)
	if got := statusOf(t, b, "maya"); got.State != "active" {
		t.Fatalf("holder state = %s, want active: a lending engine keeps serving", got.State)
	}

	borrower.Attach(200)
	c.used = 22*GiB + 512*gpu.MiB
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 18 * GiB}, gpu.Proc{PID: 201, Name: "voice", Used: 4 * GiB})
	b.Tick(context.Background())
	borrower.Release()
	c.used = 18*GiB + 512*gpu.MiB
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 18 * GiB})
	b.Tick(context.Background())
	if got, want := takeReturn(t, holder), (ReturnAsk{ID: "t1"}); got != want {
		t.Fatalf("return ask = %+v, want %+v", got, want)
	}
}

// An engine can give a little less than it was asked (Strata frees its cache
// in segments), while the card's own free memory makes up the gap. Once a card
// read shows the waiter's room free, the waiter is granted and the holder
// keeps serving. Seen live on the 4090: asked 3072 MiB, Strata gave 2939 MiB
// with 406 MiB already free, and the holder was drained in the same tick.
func TestALendTheCardCoversIsGrantedWhenTheEngineGaveLess(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "maya", 100, 101, 22*GiB)
	w := acquire(b, Request{Engine: "voice", Priority: Foreground, Needs: 4 * GiB})
	pending(t, w)
	if got, want := takeLend(t, holder), (LendAsk{MiB: 4096, FreeMiB: 2048}); got != want {
		t.Fatalf("lend ask = %+v, want %+v", got, want)
	}

	holder.Lent("t1", 3*GiB)
	c.used = 19 * GiB
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 19 * GiB})
	b.Tick(context.Background())
	borrower := granted(t, b, "voice", w)
	noDrain(t, holder)
	if got := statusOf(t, b, "maya"); got.State != "active" {
		t.Fatalf("holder state = %s, want active: a lending engine keeps serving", got.State)
	}

	borrower.Attach(200)
	c.used = 23 * GiB
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 19 * GiB}, gpu.Proc{PID: 201, Name: "voice", Used: 4 * GiB})
	b.Tick(context.Background())
	borrower.Release()
	c.used = 19 * GiB
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 19 * GiB})
	b.Tick(context.Background())
	if got, want := takeReturn(t, holder), (ReturnAsk{ID: "t1"}); got != want {
		t.Fatalf("return ask = %+v, want %+v", got, want)
	}
}

// A lend the engine refuses falls through to a drain of that same holder,
// once, and the waiter is told it is draining.
func TestRefusedLendFallsThroughToADrain(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "maya", 100, 101, 22*GiB)

	w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB})
	pending(t, w)
	takeLend(t, holder)

	holder.LendFailed("the engine can lend at most 1024 MiB")
	if why := drained(t, holder); !strings.Contains(why, "ninfer") {
		t.Fatalf("drain reason %q does not name the requester", why)
	}
	if got := event(t, b, proto.EvLendFailed); !strings.Contains(got.Detail, "at most 1024 MiB") {
		t.Fatalf("lend_failed event = %+v", got)
	}
	if ask := holder.TakeLend(); ask != nil {
		t.Fatalf("a refused holder was asked again: %+v", ask)
	}
	if why := lastWaiting(b); !strings.Contains(why, "draining maya") {
		t.Fatalf("wait reason = %q, want the drain of the holder", why)
	}
	pending(t, w)

	// The drain is the runner's to run: its engine stops, the memory leaves
	// the card, and the waiter is granted. Nothing of the lend is owed back.
	if got := statusOf(t, b, "maya"); got.State != "draining" {
		t.Fatalf("holder state = %s, want draining", got.State)
	}
	holder.Release()
	c.set()
	b.Tick(context.Background())
	granted(t, b, "ninfer", w)
}

// A lend that is never confirmed within the release grace falls back to the
// drain, with the why on the event stream.
func TestUnconfirmedLendFallsBackAfterTheGrace(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)

	w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB})
	pending(t, w)
	takeLend(t, holder)

	// The runner answers that it lent, but the card never shows the memory
	// free, and the grace passes.
	holder.Lent("t1", 4<<30)
	b.nowFn = func() time.Time { return time.Now().Add(2 * time.Hour) }
	b.Tick(context.Background())

	if why := drained(t, holder); !strings.Contains(why, "ninfer") {
		t.Fatalf("drain reason %q does not name the requester", why)
	}
	got := event(t, b, proto.EvLendFailed)
	if !strings.Contains(got.Detail, "the card did not show the memory free within 1h0m0s") {
		t.Fatalf("lend_failed event = %+v, want the grace in its detail", got)
	}
	if got := statusOf(t, b, "strata"); got.State != "draining" {
		t.Fatalf("holder state = %s, want draining", got.State)
	}
	pending(t, w)
}

// An engine can take a while to answer a lend: Strata finishes the answer it
// is streaming before it shrinks its cache. The release grace counts from the
// engine's answer, so a lend that answers inside the runner's call window and
// then shows free on the card still grants the waiter. One that never answers
// falls back once that window and the grace are both gone.
func TestALendAnsweredLateStillGrants(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	b.cfg.ReleaseGrace = 30 * time.Second
	clk := newMinClock(turnBase)
	b.nowFn = clk.now
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)

	w := acquire(b, Request{Engine: "voice", Priority: Foreground, Needs: 4 * GiB})
	pending(t, w)
	takeLend(t, holder)

	clk.set(turnBase.Add(45 * time.Second)) // the engine is still finishing an answer
	b.Tick(context.Background())
	noDrain(t, holder)

	holder.Lent("t1", 4*GiB)
	c.used = 18 * GiB
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB})
	b.Tick(context.Background())
	granted(t, b, "voice", w)
	noDrain(t, holder)
}

func TestALendNeverAnsweredFallsBackAfterTheCallWindow(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	b.cfg.ReleaseGrace = 30 * time.Second
	clk := newMinClock(turnBase)
	b.nowFn = clk.now
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)

	w := acquire(b, Request{Engine: "voice", Priority: Foreground, Needs: 4 * GiB})
	pending(t, w)
	takeLend(t, holder)

	clk.set(turnBase.Add(lend.CallTimeout + 31*time.Second))
	b.Tick(context.Background())
	if why := drained(t, holder); !strings.Contains(why, "voice") {
		t.Fatalf("drain reason %q does not name the requester", why)
	}
	got := event(t, b, proto.EvLendFailed)
	if want := "it did not answer within 1m30s"; !strings.Contains(got.Detail, want) {
		t.Fatalf("lend_failed event = %q, want %q", got.Detail, want)
	}
}

// Another holder can leave and make room without the lend. The job
// starts and finishes while the lender still has an ask or an answer
// that the card has not confirmed.
func TestLendOutlivesItsBorrower(t *testing.T) {
	for _, phase := range []string{"before pickup", "before answer", "before confirmation"} {
		t.Run(phase, func(t *testing.T) {
			b, c, _ := setup(t, lendTree(100, 101, 200, 201))
			holder := must(t, acquire(b, Request{Engine: "strata", Needs: 12 * GiB, Lend: true}))
			holder.Attach(100)
			c.set(gpu.Proc{PID: 101, Name: "strata", Used: 12 * GiB})
			b.Tick(t.Context())
			other := must(t, acquire(b, Request{Engine: "spare", Priority: Foreground, Needs: 8 * GiB, Pinned: true}))
			job := acquireW(b, Request{Engine: "job", Priority: Foreground, Needs: 8 * GiB})
			if why := firstReason(t, job); !strings.Contains(why, "waiting for strata to lend") {
				t.Fatalf("wait reason = %q, want a lend", why)
			}
			if phase != "before pickup" {
				takeLend(t, holder)
			}
			other.Release()
			b.Tick(t.Context())
			borrower := must(t, job.ch)
			if phase == "before confirmation" {
				holder.Lent("ticket", 4*GiB)
			}
			borrower.Release()
			if phase == "before pickup" {
				if ask := holder.TakeLend(); ask != nil {
					t.Fatalf("lend request after the borrower finished: %+v", ask)
				}
				return
			}
			if phase == "before answer" {
				holder.Lent("ticket", 4*GiB)
			}
			b.Tick(t.Context())
			if got := holder.TakeReturn(); got == nil || got.ID != "ticket" {
				t.Fatalf("return after the borrower finished = %+v, want ticket", got)
			}
		})
	}
}

// The take-back waits for the borrower's memory to be gone (rule 2), a
// refusal to retry keeps the memory lent and asks again on a later tick, and
// a completed take-back makes the whole card countable again.
func TestLendReturnsWhenTheBorrowerIsGone(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)
	w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB})
	takeLend(t, holder)
	holder.Lent("t1", 4<<30)
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB})
	b.Tick(context.Background())
	borrower := granted(t, b, "ninfer", w)
	borrower.Attach(200)
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB}, gpu.Proc{PID: 201, Name: "ninfer", Used: 4 * GiB})
	b.Tick(context.Background())

	// A release is not a take-back: the borrower's memory is still on the
	// card, so the holder keeps its reduced budget and is not asked yet.
	borrower.Release()
	b.Tick(context.Background())
	select {
	case <-holder.Returns():
		t.Fatal("the take-back was asked before the borrower's memory was gone")
	case <-time.After(50 * time.Millisecond):
	}

	// The driver shows the borrower gone: now the holder is asked, by ticket.
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB})
	b.Tick(context.Background())
	if got, want := takeReturn(t, holder), (ReturnAsk{ID: "t1"}); got != want {
		t.Fatalf("return ask = %+v, want %+v", got, want)
	}

	// The engine refuses: the memory is still in use. It stays lent, so a
	// waiter may still be granted that space, and the ask comes again once
	// the retry window passes.
	holder.ReturnFailed("t1", "the lent memory is still in use", true)
	b.nowFn = func() time.Time { return time.Now().Add(2 * time.Second) }
	b.Tick(context.Background())
	if got, want := takeReturn(t, holder), (ReturnAsk{ID: "t1"}); got != want {
		t.Fatalf("retry ask = %+v, want %+v", got, want)
	}

	// The engine takes it back: the whole card counts again, so the next
	// sized waiter has to be lent to afresh.
	holder.Returned("t1")
	if got := event(t, b, proto.EvReturned); got.Bytes != 4<<30 ||
		got.Detail != "strata took back the 4096 MiB it lent" {
		t.Fatalf("returned event = %+v", got)
	}
	next := acquire(b, Request{Engine: "other", Priority: Foreground, Needs: 4 * GiB})
	pending(t, next)
	if got, want := takeLend(t, holder), (LendAsk{MiB: 4096, FreeMiB: 6144, GPU: ""}); got != want {
		t.Fatalf("next lend ask = %+v, want %+v", got, want)
	}
}

// A lender that said "still in use" may take its memory back on the
// next retry. Let that finish before asking it for a larger lend.
func TestLargerBorrowerWaitsForABusyReturn(t *testing.T) {
	for _, arrival := range []string{"before", "due", "sent", "unanswered"} {
		t.Run(arrival, func(t *testing.T) {
			b, c, _ := setup(t, lendTree(100, 101, 200, 201))
			clock := newMinClock(turnBase)
			b.nowFn = clock.now
			holder := serving(t, b, c, "strata", 100, 101, 22*GiB)
			first := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB})
			takeLend(t, holder)
			holder.Lent("old", 4*GiB)
			c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB})
			b.Tick(t.Context())
			granted(t, b, "ninfer", first).Release()
			takeReturn(t, holder)
			holder.ReturnFailed("old", "still in use", true)

			due := turnBase.Add(returnRetry)
			if arrival == "before" {
				clock.set(due.Add(-time.Nanosecond))
			} else {
				clock.set(due)
			}
			if arrival == "sent" {
				b.Tick(t.Context())
			}
			next := acquireW(b, Request{Engine: "image", Priority: Foreground, Needs: 6 * GiB})
			why := firstReason(t, next)
			if got := statusOf(t, b, "strata").State; got != "active" {
				t.Fatalf("lender is %s during the return retry, want active (wait: %s)", got, why)
			}
			if !strings.Contains(why, "finish its last lend") {
				t.Fatal(why)
			}
			if arrival == "before" && holder.TakeReturn() != nil {
				t.Fatal("the busy return was retried too early")
			}
			clock.set(due)
			b.Tick(t.Context())
			if got := holder.TakeReturn(); got == nil || got.ID != "old" {
				t.Fatalf("retry = %+v, want old", got)
			}
			if arrival == "unanswered" {
				// Even a runner that keeps retrying cannot hold up a new
				// model forever. The grace is measured from its arrival.
				clock.set(due.Add(b.cfg.ReleaseGrace + time.Nanosecond))
				b.Tick(t.Context())
				drained(t, holder)
				if _, err := b.Queue(waiterID(t, b, "image"), QueueDrop, ""); err != nil {
					t.Fatal(err)
				}
				if r := <-next.ch; r.err == nil {
					t.Fatal("the dropped waiter was granted")
				}
				return
			}
			holder.Returned("old")
			if got := takeLend(t, holder); got.MiB != 6144 {
				t.Fatalf("second lend = %+v, want 6144 MiB", got)
			}
			holder.Lent("new", 6*GiB)
			c.set(gpu.Proc{PID: 101, Name: "strata", Used: 16 * GiB})
			b.Tick(t.Context())
			granted(t, b, "image", next.ch)
		})
	}
}

// A waiter that gives up while a lend is open hands the memory back: the
// holder is asked for it, and while its borrower still waits it is not.
func TestGiveUpReturnsAnOpenLend(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan result, 1)
	go func() {
		l, err := b.Acquire(ctx, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB}, nil)
		ch <- result{l, err}
	}()
	pending(t, ch)
	takeLend(t, holder)
	holder.Lent("t1", 4<<30)

	// The lend is open for this waiter, so nothing is owed back yet.
	if ask := holder.TakeReturn(); ask != nil {
		t.Fatalf("the take-back was asked while the borrower still waits: %+v", ask)
	}

	// It gives up, and the holder is asked for its memory.
	cancel()
	if r := <-ch; r.err == nil {
		t.Fatalf("the waiter was granted after its context ended: %+v", r.l)
	}
	if got, want := takeReturn(t, holder), (ReturnAsk{ID: "t1"}); got != want {
		t.Fatalf("return ask = %+v, want %+v", got, want)
	}
}

// Once the runner takes a lend ask the engine may still answer, even
// after the borrower leaves. Return every ticket, also when two borrowers
// give up inside the retry window for a single ticket.
func TestGiveUpReturnsEachLend(t *testing.T) {
	for _, timing := range []string{"before the answer", "after the answer"} {
		t.Run(timing, func(t *testing.T) {
			b, c, _ := setup(t, lendTree(100, 101, 200, 201))
			b.nowFn = func() time.Time { return turnBase }
			holder := serving(t, b, c, "strata", 100, 101, 22*GiB)
			for _, id := range []string{"first", "second"} {
				ctx, cancel := context.WithCancel(t.Context())
				ch := make(chan error, 1)
				go func() {
					_, err := b.Acquire(ctx, Request{Engine: "voice", Priority: Foreground, Needs: 4 * GiB}, nil)
					ch <- err
				}()
				takeLend(t, holder)
				if timing == "after the answer" {
					holder.Lent(id, 4*GiB)
				}
				cancel()
				if err := <-ch; err == nil {
					t.Fatal("the borrower was granted")
				}
				if timing == "before the answer" {
					holder.Lent(id, 4*GiB)
				}
				if ask := holder.TakeReturn(); ask == nil || ask.ID != id {
					t.Fatalf("take-back = %+v, want ticket %s", ask, id)
				}
				holder.Returned(id)
			}
		})
	}
}

// The engine answers one call at a time. A refusal that comes after
// the first waiter left must not be charged to the second one.
func TestLateLendRefusalDoesNotDrainForTheNextWaiter(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)
	for _, name := range []string{"first", "second"} {
		ctx, cancel := context.WithCancel(t.Context())
		_, err := b.Acquire(ctx, Request{Engine: name, Priority: Foreground, Needs: 4 * GiB}, func(string) {
			if ctx.Err() != nil {
				return
			}
			if name == "second" {
				if ask := holder.TakeLend(); ask != nil {
					t.Fatalf("two calls in flight: %+v", ask)
				}
				holder.LendFailed("first call refused")
			}
			takeLend(t, holder)
			cancel()
		})
		cancel()
		if err == nil {
			t.Fatalf("%s was granted", name)
		}
	}
}

// A queued wake can leave through Release without an Acquire giving up.
// If the lender shrinks only after the wake is freed, there will be no
// second freed event to give the ticket back.
func TestReleasedWakeGivesBackItsLend(t *testing.T) {
	b, c, _ := parkSetup(t, lendTree(100, 101, 200, 201), 32*GiB, 0)
	voice := warmLease(t, b, c, "voice", 8*GiB, 200, 201)
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)
	if err := b.Resume("voice", true); err != nil {
		t.Fatal(err)
	}
	takeLend(t, holder)
	voice.Release()
	b.Tick(t.Context())
	holder.Lent("t1", 8*GiB)
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 14 * GiB})
	b.Tick(t.Context())
	if ask := holder.TakeReturn(); ask == nil || ask.ID != "t1" {
		t.Fatalf("take-back = %+v, want the released wake's ticket", ask)
	}
}

// A run that did not declare lend calls is never asked for one: today's
// ladder drains it, and a pinned hold is not even a candidate.
func TestHolderWithoutTheCapabilityIsDrained(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := must(t, acquire(b, Request{Engine: "ninfer"}))
	holder.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "ninfer-serve", Used: 22 * GiB})
	b.Tick(context.Background())

	acquire(b, Request{Engine: "strata", Priority: Foreground, Needs: 4 * GiB})
	if why := drained(t, holder); !strings.Contains(why, "strata") {
		t.Fatalf("drain reason %q does not name the requester", why)
	}
	if ask := holder.TakeLend(); ask != nil {
		t.Fatalf("a run without lend calls was asked to lend: %+v", ask)
	}
	select {
	case <-holder.Lends():
		t.Fatal("a run without the capability got a lend ask")
	default:
	}
}

// A lend is asked only where a drain would be allowed: a pinned hold keeps
// its card, lends nothing, and the waiter is told who holds it.
func TestAPinnedHoldIsNeverAskedToLend(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := must(t, acquire(b, Request{Engine: "game", Priority: Hold, Pinned: true, Lend: true}))
	holder.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "game", Used: 22 * GiB})
	b.Tick(context.Background())

	w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB})
	pending(t, w)
	if ask := holder.TakeLend(); ask != nil {
		t.Fatalf("a pinned hold was asked to lend: %+v", ask)
	}
	noDrain(t, holder)
	if why := lastWaiting(b); !strings.Contains(why, "held by game") {
		t.Fatalf("wait reason = %q, want the hold named", why)
	}
}

// The ask covers the whole shortfall: a part of a MiB rounds up, so the
// engine never gives less than the waiter needs and the lend can confirm.
func TestLendAskRoundsTheShortfallUp(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)
	w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4*GiB + 512})
	pending(t, w)
	if got := takeLend(t, holder).MiB; got != 4097 {
		t.Fatalf("lend ask = %d MiB, want 4097: 4 GiB and 512 bytes", got)
	}
}

// An engine that reports more lent than its whole budget leaves it counting
// what the driver measures, never a wrapped-around figure.
func TestLentMoreThanTheBudgetCountsTheReading(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "maya", 100, 101, 6*GiB)
	holder.l.lend, holder.l.lentBytes = lent, 30*GiB
	b.mu.Lock()
	got := b.budget(holder.l)
	b.mu.Unlock()
	if got != 6*GiB {
		t.Fatalf("budget = %d MiB, want 6144: the driver's reading", got/gpu.MiB)
	}
}

// A drain can be refused. Wait for both the borrower's memory to leave
// and the lender to keep serving before asking it to take the lend back.
func TestConfirmedLendWaitsForTheDrainOutcome(t *testing.T) {
	for _, how := range []string{"scheduler", "stop", "park"} {
		t.Run(how, func(t *testing.T) {
			b, c, _ := parkSetup(t, lendTree(100, 101, 200, 201), 64*GiB, 0)
			holder := serving(t, b, c, "strata", 100, 101, 22*GiB)
			w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB})
			takeLend(t, holder)
			holder.Lent("t1", 4*GiB)
			engine := gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB}
			c.set(engine)
			b.Tick(t.Context())
			borrower := granted(t, b, "ninfer", w)

			borrower.Attach(200)
			c.set(engine, gpu.Proc{PID: 201, Name: "ninfer", Used: 4 * GiB})
			b.Tick(t.Context())
			// Only a scheduler drain allows parking. An explicit stop must exit.
			if how != "stop" {
				game := acquire(b, Request{Engine: "game", Priority: Foreground})
				drained(t, holder)
				if _, err := b.Queue(waiterID(t, b, "game"), QueueDrop, ""); err != nil {
					t.Fatal(err)
				}
				if r := <-game; r.err == nil {
					t.Fatal("the dropped waiter was granted")
				}
			} else {
				if _, err := b.Stop("strata"); err != nil {
					t.Fatal(err)
				}
				drained(t, holder)
			}
			if how == "park" {
				if ok, why := holder.Park(); !ok {
					t.Fatal(why)
				}
			}
			borrower.Release()
			c.set(engine)
			b.Tick(t.Context())
			if got := holder.TakeReturn(); got != nil {
				t.Fatalf("take-back during drain = %+v", got)
			}
			if how == "park" {
				holder.Parked()
				c.set()
				b.Tick(t.Context())
				if holder.l.state != parked || holder.l.lend != lendNone {
					t.Fatal("a parked engine kept the lend")
				}
				return
			}
			holder.DrainRefused("still serving")
			b.Tick(t.Context())
			if got := holder.TakeReturn(); got == nil || got.ID != "t1" {
				t.Fatalf("take-back after refusal = %+v, want t1", got)
			}
			holder.Returned("t1")
			if got := event(t, b, proto.EvReturned); got.Bytes != 4*GiB {
				t.Fatalf("returned event = %+v", got)
			}
		})
	}
}

// A holder that drains while it lends is not asked to take the memory back:
// its engine is stopping, and the borrower still holds what it was lent
// (rule 2).
func TestDrainingLenderIsNotAskedToTakeBack(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	holder := serving(t, b, c, "strata", 100, 101, 22*GiB)
	w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 4 * GiB})
	takeLend(t, holder)
	holder.Lent("t1", 4<<30)
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB})
	b.Tick(context.Background())
	borrower := granted(t, b, "ninfer", w)
	borrower.Attach(200)
	c.set(gpu.Proc{PID: 101, Name: "strata", Used: 18 * GiB}, gpu.Proc{PID: 201, Name: "ninfer", Used: 4 * GiB})
	b.Tick(context.Background())

	// A whole-card request the holder must make room for drains it.
	acquire(b, Request{Engine: "game", Priority: Foreground})
	drained(t, holder)
	select {
	case <-holder.Returns():
		t.Fatalf("a draining lender was asked to take back: %+v", holder.TakeReturn())
	case <-time.After(50 * time.Millisecond):
	}
}

// A holder that re-attaches naming its open lend comes back `lent`: the new
// daemon counts its budget less the lend, and the take-back is asked only
// once the card has room for the memory again (rule 2), the same wait the
// state already knows.
func TestReattachRestoresAnOpenLend(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	l, err := b.Reattach(Request{Engine: "maya", Lend: true, Needs: 20 * GiB, LendID: "t1", LentBytes: 8 * GiB}, 100, 10)
	if err != nil {
		t.Fatal(err)
	}
	if l.l.lend != lent || l.l.lentID != "t1" || l.l.lentBytes != 8*GiB || l.l.lentTo != nil {
		t.Fatalf("re-attached lend = state %v ticket %q bytes %d borrower %v, want lent, t1, 8 GiB, no borrower",
			l.l.lend, l.l.lentID, l.l.lentBytes, l.l.lentTo)
	}

	// A lease standing on the lent space holds the take-back: the first
	// reads after the restart show no room to bring the 8 GiB back.
	w := acquire(b, Request{Engine: "ninfer", Priority: Foreground, Needs: 8 * GiB})
	borrower := must(t, w)
	borrower.Attach(200)
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 10 * GiB}, gpu.Proc{PID: 201, Name: "ninfer", Used: 8 * GiB})
	b.Tick(context.Background())
	b.mu.Lock()
	got := b.budget(l.l)
	b.mu.Unlock()
	if got != 12*GiB {
		t.Fatalf("holder budget = %d MiB, want 12288: its 20 GiB less the 8 GiB it lent", got/gpu.MiB)
	}
	if l.l.lend != lent {
		t.Fatalf("the re-attached lend moved to %v while the card had no room", l.l.lend)
	}
	select {
	case <-l.Returns():
		t.Fatalf("the take-back was asked while the card had no room: %+v", l.TakeReturn())
	case <-time.After(50 * time.Millisecond):
	}

	// The borrower is gone and its lease is off the table: the card has
	// room, and the new daemon asks for the memory back, naming the ticket
	// it restored.
	borrower.Release()
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 10 * GiB})
	b.Tick(context.Background()) // the card shows the borrower's memory gone
	b.Tick(context.Background()) // the lease is gone from the table too
	if got, want := takeReturn(t, l), (ReturnAsk{ID: "t1"}); got != want {
		t.Fatalf("return ask = %+v, want %+v", got, want)
	}
}

// A re-attach that names no lend is today's: the holder counts its whole
// budget, exactly as before the lend existed.
func TestReattachWithoutALendCountsTheWholeBudget(t *testing.T) {
	b, c, _ := setup(t, lendTree(100, 101, 200, 201))
	l, err := b.Reattach(Request{Engine: "maya", Lend: true, Needs: 20 * GiB}, 100, 10)
	if err != nil {
		t.Fatal(err)
	}
	if l.l.lend != lendNone || l.l.lentID != "" || l.l.lentBytes != 0 {
		t.Fatalf("re-attached lend = state %v ticket %q bytes %d, want none", l.l.lend, l.l.lentID, l.l.lentBytes)
	}
	c.set(gpu.Proc{PID: 101, Name: "maya", Used: 10 * GiB})
	b.Tick(context.Background())
	b.mu.Lock()
	got := b.budget(l.l)
	b.mu.Unlock()
	if got != 20*GiB {
		t.Fatalf("holder budget = %d MiB, want 20480: its whole budget with no lend", got/gpu.MiB)
	}
}

// A return already counts against the holder again. Retrying the same
// ticket needs no extra room, even when the holder takes the whole card.
func TestRetryReservesTheReturnOnce(t *testing.T) {
	b, _, _ := setup(t, lendTree(100, 101, 200, 201))
	clk := newMinClock(turnBase)
	b.nowFn = clk.now
	b.Tick(t.Context())
	h, err := b.Reattach(Request{Engine: "strata", Lend: true, LendID: "t1", LentBytes: 4 * GiB}, 100, 10)
	if err != nil {
		t.Fatal(err)
	}
	b.Tick(t.Context())
	if ask := h.TakeReturn(); ask == nil || ask.ID != "t1" {
		t.Fatalf("first take-back = %+v", ask)
	}
	clk.set(turnBase.Add(returnRetry - time.Nanosecond))
	b.Tick(t.Context())
	if ask := h.TakeReturn(); ask != nil {
		t.Fatalf("asked too early: %+v", ask)
	}
	clk.set(turnBase.Add(returnRetry))
	b.Tick(t.Context())
	if ask := h.TakeReturn(); ask == nil || ask.ID != "t1" {
		t.Fatalf("retry = %+v, want t1", ask)
	}
}

// Two asks for a ticket can get two answers. The later one can reach
// berthd while a different ticket is already on its way back.
func TestLateReturnAnswerLeavesTheNextTicketOpen(t *testing.T) {
	b, _, _ := setup(t, lendTree(100, 101, 200, 201))
	h, err := b.Reattach(Request{Engine: "strata", Lend: true, LendID: "current", LentBytes: 4 * GiB}, 100, 10)
	if err != nil {
		t.Fatal(err)
	}
	b.Tick(t.Context())
	if ask := h.TakeReturn(); ask == nil || ask.ID != "current" {
		t.Fatalf("take-back = %+v", ask)
	}
	h.Returned("old")
	h.ReturnFailed("old", "busy", true)
	h.ReturnFailed("old", "failed", false)
	if h.l.lend != returning || h.l.lentID != "current" {
		t.Fatalf("after a late answer: state %v ticket %q", h.l.lend, h.l.lentID)
	}
	h.Returned("current")
	if h.l.lend != lendNone {
		t.Fatal("the current ticket did not close")
	}
}

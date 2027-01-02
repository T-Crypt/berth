// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// Lends. A sized waiter that does not fit beside a serving holder is granted
// beside it anyway: the holder's engine gives the shortfall, keeps serving,
// and takes the memory back once the borrower is gone (docs/design.md). The
// engine's call is the runner's; the broker only decides, asks, and believes a
// card read. One lend is open per holder at a time, and a lease in a lend is
// never parked: one state machine per share.

import (
	"fmt"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/lend"
	"github.com/T-Crypt/berth/internal/proto"
)

// lendState is a lease's place in the lend half of its state machine. The
// engine serves while lending. A drain suspends a confirmed lend until
// the runner either refuses the drain or gives up the card.
type lendState int

const (
	lendNone lendState = iota // nothing lent, no ask open
	lending                   // the runner was asked: the engine has not answered,
	// or its answer is not confirmed by a card read yet
	lent // the engine gave it and a card read shows the memory free, so it
	// counts no more here; with no borrower (lentTo nil) the take-back waits
	returning // the runner was asked to take it back, and has not answered
)

func (s lendState) String() string {
	return [...]string{"none", "lending", "lent", "returning"}[s]
}

// returnRetry is how soon a holder is asked for a take-back again after an
// ask went out or was refused. The engine's "still in use" answer says nothing
// new for a while, so a faster loop is a call storm.
const returnRetry = time.Second

// LendAsk is one lend the broker puts on a holder's runner connection.
type LendAsk struct {
	MiB     uint64 // the shortfall to give
	FreeMiB uint64 // what the driver last read free on that card
	GPU     string // the card's PCI address, "" when no read ever named one
}

// ReturnAsk asks a holder's runner to take one open lend back, naming the
// engine's ticket.
type ReturnAsk struct {
	ID string
}

// Lends delivers the wake for a lend this lease's runner has not picked up.
func (l *Lease) Lends() <-chan struct{} { return l.l.lendSig }

// Returns delivers the wake for a take-back this lease's runner has not
// picked up.
func (l *Lease) Returns() <-chan struct{} { return l.l.returnSig }

// TakeLend is the lend ask waiting on this lease's runner, or nil. The runner
// answers it with Lent or LendFailed on its own connection.
func (l *Lease) TakeLend() *LendAsk {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	ask := l.l.lendAsk
	l.l.lendAsk = nil
	return ask
}

// TakeReturn is the take-back ask waiting on this lease's runner, or nil. The
// runner answers it with Returned or ReturnFailed.
func (l *Lease) TakeReturn() *ReturnAsk {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	ask := l.l.returnAsk
	l.l.returnAsk = nil
	return ask
}

// Lent records the engine's answer: what it gave, and its ticket. Nothing is
// confirmed here. The lend stops counting against the card only when a card
// read taken after this moment shows the memory free (docs/design.md rule 1).
func (l *Lease) Lent(id string, bytes uint64) {
	b := l.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if l.l.lend != lending {
		return
	}
	l.l.lentID, l.l.lentBytes, l.l.lentRead, l.l.lentAt = id, bytes, b.reads.Load(), b.now()
	if l.l.lentTo == nil {
		// The borrower gave up while the runner was asking the engine.
		// No card read has credited this ticket, so it can go straight back.
		b.wantReturn(l.l, nil, l.l.lentAt)
		return
	}
	b.log.Info("engine lent", "lease", l.l.id, "engine", l.l.engine, "mib", bytes/gpu.MiB,
		"to", l.l.lentTo.engine, "ticket", id, "waiting", "a card read that shows the memory free")
}

// LendFailed records the runner's answer that nothing was lent. The waiter
// falls through to the park and drain ladder, and the holder keeps its full
// budget (rule 4). A lend the engine may still land (its 503) is a failed lend
// here too: its ticket is asked back, and the re-attach's ledger read
// (lend.Open) is what reconciles it.
func (l *Lease) LendFailed(why string) {
	b := l.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if l.l.lend != lending {
		return
	}
	b.failLend(l.l, why)
	b.schedule(b.now()) // the waiter takes the drain or park ladder now
}

// returningTicket keeps a late reply to a retried take-back from
// settling a different ticket. Accept an untagged reply as before.
func (h *lease) returningTicket(id string) bool {
	return h.lend == returning && (id == "" || h.lentID == id)
}

// Returned records that the engine took its memory back: the holder's budget
// is whole again, and the card may promise that space to someone else.
func (l *Lease) Returned(ticket string) {
	b := l.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if !l.l.returningTicket(ticket) {
		return
	}
	gave := l.l.lentBytes
	clearLendState(l.l)
	b.log.Info("lend returned", "lease", l.l.id, "engine", l.l.engine, "mib", gave/gpu.MiB)
	b.emit(proto.Event{Kind: proto.EvReturned, Lease: l.l.id, Engine: l.l.engine, Bytes: gave,
		Detail: fmt.Sprintf("%s took back the %d MiB it lent", l.l.engine, gave/gpu.MiB)})
	b.schedule(b.now()) // the room is real again: whoever waits on it is told
}

// ReturnFailed records a take-back the engine refused. retry says the holder
// is still lending and Berth asks again on a later tick; without it the holder
// stops counting the memory as given, and the re-attach's ledger read
// (lend.Open) is what reconciles the two.
func (l *Lease) ReturnFailed(ticket, why string, retry bool) {
	b := l.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if !l.l.returningTicket(ticket) {
		return
	}
	gave := l.l.lentBytes
	if retry {
		l.l.lend = lent
		b.log.Info("return refused", "lease", l.l.id, "engine", l.l.engine, "mib", gave/gpu.MiB, "why", why)
		return
	}
	id := l.l.lentID
	clearLendState(l.l)
	b.log.Warn("return failed", "lease", l.l.id, "engine", l.l.engine, "mib", gave/gpu.MiB, "why", why)
	b.emit(proto.Event{Kind: proto.EvLendFailed, Lease: l.l.id, Engine: l.l.engine, Bytes: gave,
		Detail: fmt.Sprintf("%s will not give back the %d MiB it lent (ticket %s): %s", l.l.engine, gave/gpu.MiB, id, why)})
	b.schedule(b.now())
}

// lendRoom is step 3 of the make-room ladder (docs/design.md): before a park
// or a drain, ask a serving holder that can give the waiter's shortfall. It
// returns the line the waiter is told and whether to wait at all: wait is
// false when the ladder must run, because no holder here can lend this waiter
// or its lend just failed. drainable is the set a drain would be allowed to
// take, so priorities, holds, turns and juggles still decide whether this
// holder gives room at all; the lend only decides how.
func (b *Broker) lendRoom(w *lease, budget cardBudget, drainable []*lease, now time.Time) (string, bool) {
	if w.needs == 0 {
		return "", false // a whole-card waiter cannot take part of a card
	}
	short := sat(w.needs, budget.avail())
	if short == 0 {
		return "", false // the fits-now branch answered already
	}
	for _, h := range drainable {
		if h.lend != lending || h.lentTo != w {
			continue
		}
		if why := b.lendOverdue(h, now); why != "" {
			// Rule 4: a lend that never freed the memory falls back.
			b.failLend(h, why)
			return "", false
		}
		return lendWhy(h, w, short), true
	}
	var finishing *lease
	for _, h := range drainable {
		if h.lend == lending && h.lentTo == nil && b.lendOverdue(h, now) != "" {
			// The last borrower's call expired between ticks.
			clearLendState(h)
		}
		if !h.lendCap || h.noLend == w || b.budget(h) < short {
			continue
		}
		if h.lend != lendNone {
			// Prefer another holder that can lend now. A previous return
			// can finish only if its room is available or already reserved.
			if finishing == nil && h.lentTo == nil &&
				(h.lend == lending || h.lend == returning || h.lend == lent && b.retirable(h.lentBytes, nil)) {
				finishing = h
			}
			continue
		}
		b.askLend(h, w, short, now)
		return lendWhy(h, w, short), true
	}
	// The old ticket has no borrower. Keep it eligible for retries and
	// give the new request at most one release grace from arrival (rule 4).
	if finishing != nil && (finishing.lend == lending || now.Sub(w.arrived) <= b.cfg.ReleaseGrace) {
		if finishing.lend == lent {
			b.wantReturn(finishing, nil, now)
		}
		return fmt.Sprintf("waiting for %s to finish its last lend", finishing.engine), true
	}
	return "", false
}

// lendWhy is the line a waiter that is waiting on a lend is told.
func lendWhy(h, w *lease, short uint64) string {
	return fmt.Sprintf("waiting for %s to lend %d MiB", h.engine, short/gpu.MiB)
}

// askLend puts a lend on a holder's runner connection and marks the holder as
// lending for w. Its budget stays whole until a card read confirms the lend:
// an engine's word never frees memory (rule 1).
func (b *Broker) askLend(h, w *lease, short uint64, now time.Time) {
	h.lend, h.lentTo, h.lendAsked = lending, w, now
	h.lendAsk = &LendAsk{MiB: (short + gpu.MiB - 1) / gpu.MiB, FreeMiB: b.snap.Free / gpu.MiB, GPU: b.cardAddr}
	select {
	case h.lendSig <- struct{}{}:
	default:
	}
	b.log.Info("lending", "lease", h.id, "engine", h.engine, "mib", short/gpu.MiB, "to", w.engine)
	b.emit(proto.Event{Kind: proto.EvLending, Lease: h.id, Engine: h.engine, Bytes: short,
		Detail: fmt.Sprintf("%s lends %d MiB to %s", h.engine, short/gpu.MiB, w.engine)})
}

// failLend takes a lend that did not land off the holder: its waiter falls
// through to the park and drain ladder, and the holder keeps its full budget
// (rule 4). A ticket the engine did open is asked back; a lend that only timed
// out has nothing to return until the ledger lists it (A2c reconciles that
// through lend.Open).
func (b *Broker) failLend(h *lease, why string) {
	w := h.lentTo
	if w == nil {
		// The original borrower has gone. A failed call left no ticket.
		clearLendState(h)
		return
	}
	id, gave := h.lentID, h.lentBytes
	h.noLend = w
	clearLendState(h)
	if id != "" {
		b.askReturn(h, id)
	}
	b.log.Warn("lend failed", "lease", h.id, "engine", h.engine, "to", engineOf(w), "mib", gave/gpu.MiB, "why", why)
	b.emit(proto.Event{Kind: proto.EvLendFailed, Lease: h.id, Engine: h.engine, Bytes: gave,
		Detail: fmt.Sprintf("%s did not lend %d MiB to %s: %s", h.engine, gave/gpu.MiB, engineOf(w), why)})
}

// clearLend takes an open lend off a holder that is draining or releasing:
// its memory goes with it. The engine is never asked to take the memory back,
// because the borrower may still hold it (rule 2) and the engine is stopping.
// A borrower that is still waiting is told by the card, not here: the memory
// it was promised is simply never freed, and it waits as it would behind a
// stowaway.
func (b *Broker) clearLend(h *lease, why string) {
	if h.lend == lendNone {
		return
	}
	gave := h.lentBytes
	clearLendState(h)
	if gave == 0 {
		return
	}
	b.log.Warn("lend dropped", "lease", h.id, "engine", h.engine, "mib", gave/gpu.MiB, "why", why)
	b.emit(proto.Event{Kind: proto.EvLendFailed, Lease: h.id, Engine: h.engine, Bytes: gave,
		Detail: fmt.Sprintf("%s gives up its lend of %d MiB: %s", h.engine, gave/gpu.MiB, why)})
}

// dropLend ends a borrow when the waiter withdraws or its lease frees
// the card. Another holder may have made room for the borrower while
// the lend was still in flight. Called with b.mu held.
func (b *Broker) dropLend(w *lease, why string) {
	for _, h := range b.leases {
		if h.lend == lendNone || h.lentTo != w {
			continue
		}
		h.noLend = nil
		if h.lentID == "" {
			if h.lendAsk != nil {
				// The runner has not taken the ask. Withdraw it.
				b.clearLend(h, w.engine+" "+why)
			} else {
				// The engine may still give the memory. Keep the call
				// open for its answer or the usual timeout.
				h.lentTo = nil
			}
			continue
		}
		// The engine gave (or may yet give) the memory: it is owed back.
		b.wantReturn(h, w, b.now())
		b.log.Info("lend no longer needed", "lease", h.id, "engine", h.engine, "mib", h.lentBytes/gpu.MiB, "to", w.engine, "why", why)
	}
}

// wantReturn forgets the departing borrower. Its claim no longer counts
// against the room even if it is still in the lease table. The return
// ask goes out when the card has room for the memory again: a lease granted
// into that space holds the take-back until it lets go, and the engine is asked
// again on a later tick. A holder whose lend is still unconfirmed is included:
// its ticket is owed back as soon as the engine answered.
func (b *Broker) wantReturn(h, gone *lease, now time.Time) {
	if h.lend == lendNone {
		return
	}
	h.lentTo = nil
	if h.lend == lent && h.state != active {
		// Remember the borrower leaving, but never ask a stopping engine
		// to grow. A refused drain lets lendTick check the room again.
		return
	}
	// A confirmed lend stopped counting against the card, so the room has to
	// be there before the memory moves back: a lease granted into that space
	// holds the take-back until it lets go. An unconfirmed lend never counted,
	// so its ticket is owed back with no room to check.
	give := h.lentBytes
	if h.lend == returning {
		// The first ask restored the holder's full budget. Count that
		// reservation once when checking room for a retry.
		give = 0
	}
	if h.lentID == "" || (h.lend != lending && !b.retirable(give, gone)) {
		return // nothing to return, or the room is taken: the tick asks again
	}
	if !h.lendRetry.IsZero() && now.Sub(h.lendRetry) < returnRetry {
		return
	}
	h.lend, h.lendRetry = returning, now
	b.askReturn(h, h.lentID)
}

// askReturn puts a take-back on the holder's runner connection.
func (b *Broker) askReturn(h *lease, id string) {
	h.returnAsk = &ReturnAsk{ID: id}
	select {
	case h.returnSig <- struct{}{}:
	default:
	}
}

// The driver's free reading can include space still promised to other
// leases. Count those budgets in full. Only the lender can shrink to
// its measured use, and the borrower is the request being checked.
func (b *Broker) lendFits(h, w *lease) bool {
	if sat(b.snap.Free, b.cfg.Reserve) < w.needs {
		return false
	}
	others := sat(b.heldWith(0, w), b.budget(h))
	return sat(b.ceiling(), others+h.used()) >= w.needs
}

// lendTick watches the waits a lend can sit in: the card read that confirms
// the memory the engine gave (rule 1), the release grace after which a lend
// that never landed falls back to a drain (rule 4), and a take-back that is
// owed another ask. Called with b.mu held, from Tick.
func (b *Broker) lendTick(key string, h *lease, now time.Time, read uint64) {
	switch h.lend {
	case lending:
		w := h.lentTo
		if w != nil && h.lentID != "" && read > h.lentRead && b.lendFits(h, w) {
			h.lend = lent
			// The driver shows the waiter's room free (rule 1), so the books
			// follow it: an engine that gave a little less than asked, with
			// the card's own free memory making up the rest, has still lent
			// the waiter its room.
			h.lentBytes += sat(w.needs, sat(b.ceiling(), b.heldWith(0, w)))
			b.log.Info("lend confirmed", "lease", key, "engine", h.engine, "mib", h.lentBytes/gpu.MiB, "to", w.engine)
			b.emit(proto.Event{Kind: proto.EvLent, Lease: key, Engine: h.engine, Bytes: h.lentBytes,
				Detail: fmt.Sprintf("%s lent %d MiB to %s; the card shows it free", h.engine, h.lentBytes/gpu.MiB, w.engine)})
			return
		}
		if why := b.lendOverdue(h, now); why != "" {
			b.failLend(h, why)
		}
	case returning:
		// An ask that never reached the runner, or a refusal to retry, is due
		// another one once the window passes.
		if h.returnAsk == nil && !h.lendRetry.IsZero() && now.Sub(h.lendRetry) >= returnRetry {
			b.wantReturn(h, nil, now)
		}
	case lent:
		if h.lentTo == nil {
			b.wantReturn(h, nil, now)
		}
	}
}

// lendOverdue is why a lend the card has not shown free is out of time (rule
// 4), or "" while it may still land. Before the engine answers, its call gets
// the runner's window (lend.CallTimeout), since Strata first finishes the answer
// it is streaming; a call that runs out comes back as LendFailed, and this is
// the backstop after it. Once the engine answered, the release grace counts
// from that answer.
func (b *Broker) lendOverdue(h *lease, now time.Time) string {
	if h.lentID == "" {
		if wait := lend.CallTimeout + b.cfg.ReleaseGrace; now.Sub(h.lendAsked) > wait {
			return "it did not answer within " + wait.String()
		}
		return ""
	}
	if now.Sub(h.lentAt) > b.cfg.ReleaseGrace {
		return "the card did not show the memory free within " + b.cfg.ReleaseGrace.String()
	}
	return ""
}

// clearLendState leaves the lend half of the machine: no ask open, nothing
// counted as given, no borrower. The waiter a lend failed for (noLend) belongs
// to the caller that failed it, and the engine's ticket is the caller's to ask
// back.
func clearLendState(h *lease) {
	h.lend, h.lentID, h.lentBytes, h.lentRead, h.lendAsked, h.lentAt = lendNone, "", 0, 0, time.Time{}, time.Time{}
	h.lentTo, h.lendAsk, h.returnAsk = nil, nil, nil
	h.lendRetry = time.Time{} // the next ticket is not a retry of this one
}

// heldWith is what the card would count with give bytes back in their holder's
// hands and minus gone from it: the state the card is moving to, not the one it
// is in now.
func (b *Broker) heldWith(give uint64, minus *lease) uint64 {
	var held uint64
	for _, l := range b.leases {
		if l != minus {
			held += b.budget(l)
		}
	}
	return held + give
}

// retirable is whether the card can take a holder's lent memory back: the
// ceiling still covers what the card would count once it is back, with gone off
// it. This is rule 2's no-overlap pointed the other way: Berth never hands a
// holder memory that another lease was granted into. A card with no measurement
// has nothing to check.
func (b *Broker) retirable(give uint64, gone *lease) bool {
	if b.snap.Total == 0 {
		return true
	}
	return b.ceiling() >= b.heldWith(give, gone)
}

// engineOf names a lease's engine, or "" for a lease that is already gone.
func engineOf(l *lease) string {
	if l == nil {
		return ""
	}
	return l.engine
}

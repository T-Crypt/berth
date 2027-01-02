// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// A lease on several cards. Each card's broker queues one share of it with
// the same lease ID and the same place in the node's arrival order, and
// schedules that share as it schedules any waiter: it drains holders the
// share outranks. A share that fits takes nothing. It keeps the head of its
// card's queue and pokes its gang, and the gang grants every share at once,
// under every card's lock, only when each one still fits. So no card is held
// idle while another is awaited. Two gangs never wait on each other: the one
// that arrived first stands ahead of the other on every card, and a gang
// takes the cards' locks in card-name order.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/T-Crypt/berth/internal/proto"
)

// shareQueued, when set, runs after each share is queued: tests use it to
// interleave two gangs.
var shareQueued func(engine, card string)

type share struct {
	b *Broker
	l *lease
}

type gang struct {
	// cards is complete before the first share is visible. A queue
	// override can arrive while shares is still growing.
	cards  []*Broker // in card-name order
	shares []share   // queued in the same order
	kick   chan struct{}
	done   <-chan struct{}
	stop   context.CancelCauseFunc
}

// stopped is visible on every card before Queue or lockOut returns, even
// while AcquireAll is joining the other queues or reporting a wait.
func (g *gang) stopped() bool {
	select {
	case <-g.done:
		return true
	default:
		return false
	}
}

// schedule gives each card a turn once the gang has finished joining.
func (g *gang) schedule() {
	for _, s := range g.shares {
		s.b.mu.Lock()
		s.b.schedule(s.b.now())
		s.b.mu.Unlock()
	}
}

// switchTo reaches one queued lease, including any cards it has yet to
// join. Lock in grant order and check for a grant or withdrawal in the gap.
func (g *gang) switchTo(engine string) error {
	for _, b := range g.cards {
		b.mu.Lock()
		defer b.mu.Unlock()
	}
	for _, s := range g.shares {
		if !slices.Contains(s.b.queue, s.l) {
			return notFound(engine + " has no queued lease")
		}
	}
	for _, s := range g.shares {
		s.b.switchWaiter(s.l)
	}
	return nil
}

// poke tells the gang a share fits. Called with that share's b.mu held, so
// it never blocks.
func (g *gang) poke() {
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

// shareFits rechecks the share's turn under all the cards' locks. As in
// schedule, a waiter outside its window steps aside, and an aged waiter
// that no drain can help lets a smaller request through.
func (b *Broker) shareFits(l *lease, now time.Time) bool {
	b.applyBookings(now)
	b.ageWaiters(now)
	b.sortQueueAt(now)
	for _, w := range b.queue {
		if !w.window.Contains(now) {
			continue
		}
		if w != l && !w.aged {
			return false
		}
		ok, _, victims := b.evaluate(w, now)
		if w == l {
			return ok && (!b.snap.APU || b.apuAdmissionWait() == "")
		}
		if ok || len(victims) > 0 {
			return false
		}
	}
	return false
}

// commit grants every share if each is next on its card and fits there now.
func (g *gang) commit() bool {
	for _, s := range g.shares {
		s.b.mu.Lock()
	}
	defer func() {
		for i := len(g.shares) - 1; i >= 0; i-- {
			g.shares[i].b.mu.Unlock()
		}
	}()
	if g.stopped() {
		return false
	}
	// A window or booking can change while we wait for the last lock.
	now := g.shares[0].b.now()
	for _, s := range g.shares {
		b := s.b
		if b.cardState != "" || b.observationWait(now) != "" || b.reattaching(now) > 0 {
			return false
		}
		if !b.shareFits(s.l, now) {
			return false
		}
	}
	for _, s := range g.shares {
		s.b.grant(s.l, now)
	}
	for _, s := range g.shares {
		s.b.schedule(now)
	}
	return true
}

// AcquireAll asks for one lease on every card in cards, granted on all of
// them at once or on none, and returns its share on each card in the order
// given. One card is a plain Acquire. needs is the size on each card, in
// the order of cards; nil gives every share r.Needs. The cards must share
// the node's IDs and Seq.
func AcquireAll(ctx context.Context, cards []*Broker, needs []uint64, r Request, onWait func(string)) ([]*Lease, error) {
	if r.Training {
		needs = nil
	}
	r = r.asTraining()
	per := shareRequests(cards, needs, r)
	if len(cards) == 1 {
		l, err := cards[0].Acquire(ctx, per[cards[0]], onWait)
		if err != nil {
			return nil, err
		}
		return []*Lease{l}, nil
	}
	sorted := slices.Clone(cards)
	slices.SortFunc(sorted, func(a, b *Broker) int { return strings.Compare(a.cfg.Card, b.cfg.Card) })
	for _, b := range sorted {
		b.mu.Lock()
		err := b.refuse(per[b])
		b.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	id := fmt.Sprintf("%s-%d", r.Engine, sorted[0].cfg.IDs.Add(1))
	arrived := sorted[0].cfg.Seq.Add(1)
	waiting, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	g := &gang{cards: sorted, kick: make(chan struct{}, 1), done: waiting.Done(), stop: stop}
	waits := make(chan string, 8)
	for _, b := range sorted {
		b.mu.Lock()
		if g.stopped() {
			b.mu.Unlock()
			break
		}
		l := newLease(id, per[b], b.now())
		l.arrivedN, l.gang = arrived, g
		if len(g.shares) > 0 {
			// An override takes every card lock, including this one.
			// Join with the same operator order as the first share.
			l.takeOrder(g.shares[0].l)
			l.switched = g.shares[0].l.switched
		}
		b.queue = append(b.queue, l)
		b.log.Info("acquire", "lease", l.id, "engine", l.engine, "priority", l.prio, "needs_mib", l.needs>>20, "cards", len(sorted))
		b.emit(proto.Event{Kind: proto.EvRequested, Lease: l.id, Engine: l.engine, Bytes: l.needs, Detail: l.prio.String()})
		if l.training {
			b.lockOut(l)
		}
		g.shares = append(g.shares, share{b, l})
		b.mu.Unlock()
		if shareQueued != nil {
			shareQueued(l.engine, b.cfg.Card)
		}
		go func() {
			for {
				select {
				case why := <-l.waitCh:
					select {
					case waits <- b.cfg.Card + ": " + why:
					case <-g.done:
						return
					}
				case <-g.done:
					return
				}
			}
		}()
	}
	g.schedule()

	if wait := sorted[0].waitFor(r); wait > 0 {
		// Expire every share even while onWait is writing to the client.
		timer := time.AfterFunc(wait, func() {
			stop(fmt.Errorf("gave up after %s", wait))
		})
		defer timer.Stop()
	}
	giveUp := func(why string) error {
		stop(nil)
		if len(g.shares) == 0 {
			return fmt.Errorf("%w: %s", ErrRefused, why)
		}
		var first error
		for _, s := range g.shares {
			if err := s.b.abandon(s.l, why); first == nil {
				first = err
			}
		}
		return first
	}
	for {
		select {
		case <-g.kick:
			if g.commit() {
				out := make([]*Lease, len(cards))
				for i, c := range cards {
					for _, s := range g.shares {
						if s.b == c {
							out[i] = &Lease{b: s.b, l: s.l}
						}
					}
				}
				return out, nil
			}
		case why := <-waits:
			if onWait != nil && !g.stopped() {
				// A job already behind us on an idle card needs a turn
				// when we leave, even if the write outlasts its wait.
				disarm := context.AfterFunc(waiting, g.schedule)
				onWait(why)
				disarm()
			}
		case <-g.done:
			if err := ctx.Err(); err != nil {
				return nil, giveUp(err.Error())
			}
			return nil, giveUp(context.Cause(waiting).Error())
		}
	}
}

// ReattachAll leases every card in cards again, under one lease ID, to an
// engine that held a lease on all of them and outlived its daemon. It is
// all or none: a card that refuses hands back the shares already taken.
func ReattachAll(cards []*Broker, needs []uint64, r Request, pid int, start uint64) ([]*Lease, error) {
	per := shareRequests(cards, needs, r)
	// Ask every card first: a run that has to wait on one of them asks again
	// every 2 s, and must not take and hand back the others each time.
	for _, b := range cards {
		if why := b.waitsForCard(per[b], pid, start); why != "" {
			return nil, fmt.Errorf("%w: %w", ErrRefused, notYet(b.cfg.Card+": "+why))
		}
	}
	id := fmt.Sprintf("%s-%d", r.Engine, cards[0].cfg.IDs.Add(1))
	out := make([]*Lease, 0, len(cards))
	for _, b := range cards {
		l, err := b.reattach(id, per[b], pid, start)
		if err != nil {
			for _, got := range out {
				got.Release()
			}
			return nil, err
		}
		out = append(out, l)
	}
	return out, nil
}

// shareRequests is the request each card's share is made from: r, with that
// card's size from needs (in the order of cards) when needs is given.
func shareRequests(cards []*Broker, needs []uint64, r Request) map[*Broker]Request {
	per := make(map[*Broker]Request, len(cards))
	for i, b := range cards {
		rr := r
		if needs != nil {
			rr.Needs = needs[i]
		}
		per[b] = rr
	}
	return per
}

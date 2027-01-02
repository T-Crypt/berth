// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// The operator's hand on the queue. Berth orders waiters by priority, then
// arrival, and nobody has to manage it; berth queue is for the times the
// operator wants it otherwise. Every change is an event, so the log shows
// that a person moved the line, not the scheduler.

import (
	"fmt"
	"slices"

	"github.com/T-Crypt/berth/internal/proto"
)

// QueueAction is one operator change to a waiter.
type QueueAction string

const (
	// QueueBump moves the waiter to the front of its priority class.
	QueueBump QueueAction = "bump"
	// QueuePrio moves the waiter to another priority class.
	QueuePrio QueueAction = "prio"
	// QueueDrop refuses the waiter, the way a timeout would.
	QueueDrop QueueAction = "drop"
)

// dropReason is what a dropped waiter is told.
const dropReason = "dropped from the queue by the operator (berth queue drop)"

// Queue applies one operator change to the waiter with lease ID id. prio is
// the new class for QueuePrio: batch, interactive or foreground. A hold is a
// pin, not a queue position, and a training's place is fixed by the lock, so
// neither can be changed here. The returned line says what changed.
func (b *Broker) Queue(id string, action QueueAction, prio string) (string, error) {
	b.mu.Lock()
	i := slices.IndexFunc(b.queue, func(q *lease) bool { return q.id == id })
	if i < 0 {
		b.mu.Unlock()
		return "", notFound(fmt.Sprintf("no waiter %s on this card", id))
	}
	w := b.queue[i]
	reordering := w.gang != nil && (action == QueueBump || action == QueuePrio)
	if reordering {
		// Take the same lock order as the grant, including the cards
		// still to queue. A grant or a withdrawal may have won the gap.
		b.mu.Unlock()
		g := w.gang
		for _, card := range g.cards {
			card.mu.Lock()
		}
		defer func() {
			for i := len(g.cards) - 1; i >= 0; i-- {
				g.cards[i].mu.Unlock()
			}
		}()
		for _, s := range g.shares {
			if !slices.Contains(s.b.queue, s.l) {
				return "", notFound(fmt.Sprintf("no waiter %s on this card", id))
			}
		}
	} else {
		defer b.mu.Unlock()
	}
	if w.training {
		return "", fmt.Errorf("%s is a training: its place is fixed by the card's lock", id)
	}
	if w.basePrio == Hold {
		return "", fmt.Errorf("%s is a hold and cannot be changed in the queue", id)
	}
	var detail string
	switch action {
	case QueueBump:
		w.bumpedN = b.order()
		b.sortQueue()
		detail = "moved to the front of its class by the operator"
	case QueuePrio:
		p, err := ParsePriority(prio)
		if err != nil || p == Hold {
			return "", fmt.Errorf("priority %q: use batch, interactive or foreground", prio)
		}
		detail = fmt.Sprintf("priority %s -> %s by the operator", w.prio, p)
		w.prio, w.basePrio, w.operatorPrio, w.booking = p, p, true, ""
		b.sortQueue()
	case QueueDrop:
		b.queue = slices.Delete(b.queue, i, i+1)
		b.refuseQueued(w, dropReason)
		detail = "dropped by the operator"
	default:
		return "", fmt.Errorf("unknown queue action %q (bump, prio, drop)", action)
	}
	b.noteOrder(w, detail)
	if reordering {
		for _, s := range w.gang.shares {
			if s.l != w {
				s.l.takeOrder(w)
				s.b.sortQueue()
				s.b.noteOrder(s.l, detail)
			}
		}
		// A new head may already fit. Give each card a turn after
		// every share has the new order, without waiting for a poll.
		for _, s := range w.gang.shares {
			s.b.schedule(s.b.now())
		}
	} else {
		b.schedule(b.now())
	}
	return detail, nil
}

// takeOrder copies only a person's changes. Bookings belong to each card.
func (l *lease) takeOrder(from *lease) {
	l.bumpedN = from.bumpedN
	if from.operatorPrio {
		l.prio, l.basePrio, l.operatorPrio, l.booking = from.basePrio, from.basePrio, true, ""
	}
}

func (b *Broker) noteOrder(w *lease, detail string) {
	b.emit(proto.Event{Kind: proto.EvQueueOverride, Lease: w.id, Engine: w.engine, Detail: detail})
	b.log.Info("queue override", "lease", w.id, "engine", w.engine, "change", detail)
}

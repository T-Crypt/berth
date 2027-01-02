// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// A waiter's place in the queue and its start estimate. The head is next
// in line; each seat behind counts the waiters ahead and names the one
// directly ahead. The place is the queue's own order (priority, then the
// broker's arrival count), never a prediction: nobody behind a blocked
// waiter jumps it. The estimate prices only what the swap book has
// measured, one start per waiter ahead plus the waiter's own, from the
// tier each starts in: a resumed park is warm, everything else is cold.
// The measured sum is the number; an unmeasured start says "unmeasured"
// and adds none; the holder's drain is never in it, because a request
// runs as long as it runs.

import (
	"fmt"
	"time"

	"github.com/T-Crypt/berth/internal/swapcost"
)

// ordinal is a seat's number in English: 1st, 2nd, 3rd, 4th, with the
// teens as th no matter what the last digit says (11th, 12th, 13th).
func ordinal(n int) string {
	suffix := "th"
	switch n % 100 {
	case 11, 12, 13:
	default:
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return fmt.Sprintf("%d%s", n, suffix)
}

// placeLine is the opening of a wait reason: the head reads "next in
// line", each seat behind reads its ordinal and the lease directly ahead,
// by priority and engine.
func placeLine(seat int, ahead *lease) string {
	if ahead == nil {
		return "next in line: "
	}
	return fmt.Sprintf("%s in line (behind %s %s): ", ordinal(seat), ahead.effectivePrio().String(), ahead.engine)
}

// notifyWait tells every waiter where it stands: the head reads its place
// and the reason the queue is blocked, each seat behind reads its place,
// the lease directly ahead and the same reason, because the queue advances
// only when its head is granted. Where the swap book has measured the
// starts in a waiter's chain, the line ends with the start estimate.
// Called with b.mu held.
func (b *Broker) notifyWait(q []*lease, headWhy string) {
	var cost startCost
	for i, w := range q {
		var ahead *lease
		if i > 0 {
			ahead = q[i-1]
		}
		reason := placeLine(i+1, ahead) + headWhy
		b.addStart(&cost, w)
		if est := cost.line(); est != "" {
			reason += "; " + est
		}
		b.setWait(w, reason)
	}
}

// startCost accumulates one prefix of the queue. Each seat adds its own
// start once, including any unmeasured one. Keep the sum in nanoseconds
// until it is reported so fractional seconds carry over to the next seat.
type startCost struct {
	total      time.Duration
	starts     int
	unmeasured int
}

func (b *Broker) addStart(sc *startCost, w *lease) {
	book := b.cfg.SwapCost
	if book == nil {
		return
	}
	sc.starts++
	if es := book.Estimate(w.key(), b.startTier(w)); es.Known {
		sc.total += es.Took
	} else {
		sc.unmeasured++
	}
}

// line is the estimate a wait reason ends with, or "" when the cost
// carries nothing.
func (sc startCost) line() string {
	ahead := sc.starts - 1
	switch {
	case sc.starts == 0:
		return ""
	case sc.unmeasured == 0:
		line := fmt.Sprintf("start about %d s once the card frees", int(sc.total.Seconds()))
		if ahead > 0 {
			line += " (" + startsWord(ahead) + " ahead, measured)"
		} else {
			line += " (measured)"
		}
		return line
	case sc.unmeasured == sc.starts:
		return "its start is unmeasured"
	default:
		return fmt.Sprintf("start at least %d s once the card frees (%s ahead, %d unmeasured)",
			int(sc.total.Seconds()), startsWord(ahead), sc.unmeasured)
	}
}

// startsWord is a count of starts as the reader sees it: "1 start",
// "2 starts".
func startsWord(n int) string {
	if n == 1 {
		return "1 start"
	}
	return fmt.Sprintf("%d starts", n)
}

// startTier is the tier a waiting engine starts in: one that came back
// from a park holds its weights in RAM and resumes warm, everything else
// starts cold, because the broker cannot see the page cache.
func (b *Broker) startTier(w *lease) swapcost.Tier {
	if w.resumed {
		return swapcost.Warm
	}
	return swapcost.Cold
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// Juggles. Two leases at the same priority drain each other ("last switch
// wins"), which is right for a person switching models and wrong when two
// clients ask for different engines at once: the card flips back and forth
// and every client fails. A drain of a holder granted less than JuggleWindow
// ago, by a waiter at the same priority, is a juggle. The engine order
// decides it (Config.Order, else the engine with the most card-hours through
// Berth over the last 7 days, else the holder keeps the card), and the verdict
// stands for JuggleWindow: the loser's engine waits instead of draining the
// winner, and a waiter that lost keeps waiting until the winner releases or
// its own wait runs out. Outside a juggle, last switch wins as before.

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/T-Crypt/berth/internal/fsx"
	"github.com/T-Crypt/berth/internal/proto"
)

const (
	// DefaultJuggleWindow is how soon after a grant an equal-priority drain
	// counts as a juggle.
	DefaultJuggleWindow = 15 * time.Second
	usageDays           = 7
)

// A losing engine can have several winners on a shared card. A retry
// respects each verdict until it expires or the winning lease leaves.
type lossID struct {
	loser  string // engine or group
	winner string // lease id
}

type verdict struct {
	until time.Time
	why   string
}

// A waiter that lost keeps waiting even after the retry window expires.
type losses map[string]string // winning lease id -> reason

func (l *lease) rememberLoss(id, why string) {
	if l.lostTo == nil {
		l.lostTo = make(losses)
	}
	l.lostTo[id] = why
}

// key is what the order and the usage hours are kept by: the lease's group
// (llama-swap runs every model under its own name, all in group
// "llama-swap"), else its engine name.
func (l *lease) key() string {
	if l.group != "" {
		return l.group
	}
	return l.engine
}

func (b *Broker) juggleWindow() time.Duration {
	if b.cfg.JuggleWindow < 0 {
		return 0 // off: last switch always wins
	}
	if b.cfg.JuggleWindow == 0 {
		return DefaultJuggleWindow
	}
	return b.cfg.JuggleWindow
}

// outranks says whether engine a beats engine b in a juggle, and why. A tie
// is not a win: the holder keeps the card.
func (b *Broker) outranks(a, bk string, now time.Time) (bool, string) {
	if len(b.cfg.Order) > 0 {
		ia, ib := orderIndex(b.cfg.Order, a), orderIndex(b.cfg.Order, bk)
		if ia != ib {
			return ia < ib, fmt.Sprintf("order: %s", strings.Join(b.cfg.Order, " > "))
		}
	}
	ha, hb := b.usageHours(a, now), b.usageHours(bk, now)
	if ha != hb {
		return ha > hb, fmt.Sprintf("usage: %s %.1f h vs %s %.1f h on the card in %d days", a, ha, bk, hb, usageDays)
	}
	return false, "a tie; the holder keeps the card"
}

func orderIndex(order []string, k string) int {
	if i := slices.Index(order, k); i >= 0 {
		return i
	}
	return len(order) // unlisted engines rank after every listed one
}

// A ranking is provisional until the broker knows which holders must
// give way. A model can fit beside a busy peer after draining a third one.
type juggle struct {
	winner, loser *lease
	detail        string
	rank          string // empty for an earlier verdict the waiter would inherit
}

// keeps compares an equal-priority waiter w with holder h. The decision
// only counts if h actually gives way or prevents w from taking the card.
func (b *Broker) keeps(h, w *lease, now time.Time, choices map[*lease]juggle) (bool, string) {
	if w.switched {
		return false, "" // a person's switch is the last switch: it wins
	}
	if _, bt := b.batchOf(w); bt != nil {
		return false, "" // a batch asked for the card on purpose, as a switch does
	}
	if why, ok := w.lostTo[h.id]; ok {
		return true, why
	}
	if v, ok := b.verdicts[lossID{loser: w.key(), winner: h.id}]; ok && now.Before(v.until) {
		choices[h] = juggle{winner: h, loser: w, detail: v.why}
		return true, v.why
	}
	win := b.juggleWindow()
	if win == 0 || h.granted.IsZero() || h.reattach || now.Sub(h.granted) >= win {
		return false, "" // a switch, not a juggle: last switch wins
	}
	if h.switched {
		// A person just switched to the holder; a request no person made
		// does not take it back inside the window, busy or not (a start
		// that is still loading reads as neither).
		return true, fmt.Sprintf("%s was switched to by hand %s ago", h.key(), now.Sub(h.granted).Round(time.Second))
	}
	if busy, known := b.holderBusy(h); known && !busy {
		return false, "" // the holder is idle: handing over costs nobody a request
	}
	if h.key() == w.key() {
		// Two leases of one engine (or one llama-swap group) with the
		// holder busy: the holder keeps the card, as a tie always did, but
		// that is a queue, not a juggle, so no verdict and no count.
		return true, fmt.Sprintf("%s already holds the card", h.key())
	}
	wins, why := b.outranks(w.key(), h.key(), now)
	if wins {
		msg := fmt.Sprintf("juggle: %s takes the card from %s (%s)", w.key(), h.key(), why)
		choices[h] = juggle{winner: w, loser: h, detail: msg, rank: why}
		return false, ""
	}
	msg := fmt.Sprintf("juggle: %s keeps the card over %s (%s)", h.key(), w.key(), why)
	choices[h] = juggle{winner: h, loser: w, detail: msg, rank: why}
	return true, msg
}

// Record only the contests that determined which engines give way.
func (b *Broker) recordJuggles(w *lease, now time.Time, choices map[*lease]juggle, selected []*lease) {
	for _, h := range selected {
		j, ok := choices[h]
		if !ok {
			continue
		}
		if j.loser == w {
			w.rememberLoss(j.winner.id, j.detail)
		}
		if j.rank == "" {
			continue // the earlier verdict already has a count and an expiry
		}
		key := lossID{loser: j.loser.key(), winner: j.winner.id}
		b.verdicts[key] = verdict{until: now.Add(b.juggleWindow()), why: j.detail}
		b.counters.JugglesStopped++
		b.log.Info("juggle", "winner", j.winner.id, "loser", j.loser.id, "why", j.rank)
		b.emit(proto.Event{Kind: proto.EvJuggle, Lease: j.winner.id, Engine: j.winner.engine, Detail: j.detail})
	}
}

// pruneVerdicts drops verdicts that expired or whose winner is gone.
func (b *Broker) pruneVerdicts(now time.Time) {
	for _, w := range b.queue {
		for id := range w.lostTo {
			if _, held := b.leases[id]; !held {
				delete(w.lostTo, id)
			}
		}
	}
	for k, v := range b.verdicts {
		if now.Before(v.until) {
			if _, held := b.leases[k.winner]; held || slices.ContainsFunc(b.queue, func(l *lease) bool { return l.id == k.winner }) {
				continue
			}
		}
		delete(b.verdicts, k)
	}
}

// usage is card-seconds per engine key per UTC day, the default ranking.
type usage map[string]map[string]float64 // "2006-01-02" -> key -> seconds

func day(t time.Time) string { return t.UTC().Format("2006-01-02") }

// accountUsage credits every lease on the card with the time since the last
// tick. A gap longer than a few polls (a stopped daemon, a suspended machine)
// is not credited.
func (b *Broker) accountUsage(now time.Time) {
	last := b.usageAt
	b.usageAt = now
	if last.IsZero() {
		return
	}
	dt := now.Sub(last)
	if dt <= 0 || dt > 10*b.cfg.Poll+10*time.Second {
		return
	}
	d := day(now)
	for _, l := range b.leases {
		if l.state != active && l.state != draining {
			continue
		}
		if b.usage[d] == nil {
			b.usage[d] = map[string]float64{}
		}
		b.usage[d][l.key()] += dt.Seconds()
		b.usageDirty = true
	}
}

func (b *Broker) usageHours(k string, now time.Time) float64 {
	var s float64
	for i := 0; i < usageDays; i++ {
		s += b.usage[day(now.AddDate(0, 0, -i))][k]
	}
	return float64(int(s/36)) / 100 // hours, two decimals, so a few seconds do not flip a rank
}

func loadUsage(path string) (usage, error) {
	u := usage{}
	data, err := os.ReadFile(path)
	if err != nil {
		return u, err
	}
	return u, json.Unmarshal(data, &u)
}

// persistUsage writes the usage file at most once a minute, and drops days
// older than the window.
func (b *Broker) persistUsage(now time.Time, force bool) {
	if b.cfg.UsageFile == "" {
		return
	}
	b.mu.Lock()
	if !b.usageDirty || (!force && now.Sub(b.usageSaved) < time.Minute) {
		b.mu.Unlock()
		return
	}
	cut := day(now.AddDate(0, 0, -usageDays))
	for d := range b.usage {
		if d < cut {
			delete(b.usage, d)
		}
	}
	data, err := json.Marshal(b.usage)
	b.usageDirty, b.usageSaved = false, now
	b.mu.Unlock()
	if err == nil {
		err = fsx.WriteFile(b.cfg.UsageFile, data, 0o600)
	}
	if err != nil {
		b.log.Warn("engine usage not saved; the default ranking will not survive a restart", "file", b.cfg.UsageFile, "err", err)
	}
}

// priorityStatus is the ranking as the node applies it now.
func (b *Broker) priorityStatus(now time.Time) *proto.PriorityStatus {
	ps := &proto.PriorityStatus{Order: b.cfg.Order, JuggleWindow: b.juggleWindow().Seconds()}
	keys := map[string]bool{}
	for _, k := range b.cfg.Order {
		keys[k] = true
	}
	for i := 0; i < usageDays; i++ {
		for k := range b.usage[day(now.AddDate(0, 0, -i))] {
			keys[k] = true
		}
	}
	for _, l := range b.leases {
		keys[l.key()] = true
	}
	for k := range keys {
		ps.Engines = append(ps.Engines, proto.EngineRank{Engine: k, Hours7d: b.usageHours(k, now)})
	}
	sort.SliceStable(ps.Engines, func(i, j int) bool {
		a, c := ps.Engines[i], ps.Engines[j]
		if len(b.cfg.Order) > 0 {
			if ia, ic := orderIndex(b.cfg.Order, a.Engine), orderIndex(b.cfg.Order, c.Engine); ia != ic {
				return ia < ic
			}
		}
		if a.Hours7d != c.Hours7d {
			return a.Hours7d > c.Hours7d
		}
		return a.Engine < c.Engine
	})
	for i := range ps.Engines {
		ps.Engines[i].Rank = i + 1
	}
	if len(b.cfg.Order) > 0 {
		ps.Source = "order"
	} else {
		ps.Source = "usage"
	}
	return ps
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package gateway

// Background engines. An engine with background = true runs whenever the
// card is free: a tagger, an indexer, a transcription queue. The gateway
// starts it at batch priority once the card has been free for the engine's
// idle_after; any other request drains it as it drains any batch lease, and
// it stays out until the card is free that long again, so a game or a hold
// keeps it out for as long as it lasts.

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/fit"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/proto"
)

// DefaultIdleAfter is how long the card must be free before a background
// engine starts, when its entry names no idle_after.
const DefaultIdleAfter = 60 * time.Second

// A start in cooldown would fail immediately in ensure. Keep the
// card's idle time for the next engine. An ongoing start can be joined.
func (g *Gateway) startCooling(name string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.failed[name]
	return f != nil && now.Before(f.until) && g.running[name] == nil
}

// A refused cold start would spend the card's idle time. A start
// already in progress needs no new admission check.
func (g *Gateway) backgroundFits(e *config.Engine, available func() (uint64, bool)) bool {
	if e.NeedsRAMMiB == 0 {
		return true
	}
	avail, ok := available()
	if !ok || decideGuard(avail, g.headroomFloor(), e.NeedsRAMMiB<<20).allow {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.running[e.Name] != nil
}

// An online router can have no model holding the card. Probing it
// again would spend the idle interval without starting anything.
func backgroundUp(st *proto.Status, e *config.Engine) bool {
	for _, live := range st.Engines {
		if live.Up && live.Name == e.Name && (live.Type == "" || live.Type == e.Type) &&
			strings.TrimRight(live.URL, "/") == strings.TrimRight(e.URL, "/") {
			return true
		}
	}
	return false
}

// Background starts the background engines while ctx lives, checking the
// card every `every` (0 = 5 s): queued ComfyUI jobs as soon as the card is
// free, then one background engine at a time, the first in berth.toml whose
// card has been free for its idle_after.
func (g *Gateway) Background(ctx context.Context, every time.Duration) {
	var bg []*config.Engine
	var queue bool
	for i := range g.Engines {
		e := &g.Engines[i]
		if e.Background {
			bg = append(bg, e)
		}
		if queuesComfy(e) {
			queue = true
		}
	}
	if len(bg) == 0 && !queue {
		return
	}
	if every <= 0 {
		every = 5 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	// freeSince is when each engine's cards (its gpu key) were last seen to
	// turn free; a card in use drops its key.
	freeSince := map[string]time.Time{}
	// The first probe can take several polls before a lease exists.
	// Track the physical cards, including aliases and partial overlaps.
	starting := map[string]<-chan struct{}{}
	var offered map[string]string // last workflow offered on each card
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// Retire completed starts before reading the new lease state.
		for card, done := range starting {
			select {
			case <-done:
				delete(starting, card)
			default:
			}
		}
		busy := g.submitting.Load()
		submit := queue
		var st *proto.Status
		var queued map[string]string
		if len(bg) != 0 {
			st = g.nodeStatus()
			if st != nil && queue {
				queued = g.deferredCards(st, busy)
			}
		}
		now := time.Now()
		// Share one reading per poll. ensure checks again before a launch.
		available := sync.OnceValues(g.memAvailable)
		// Observe every card on each poll. A closed window or an
		// earlier choice must not hide a busy interval.
		var started *config.Engine
		for _, e := range bg {
			view := node.View(st, e.GPU)
			if !fit.CardFree(view) {
				delete(freeSince, e.GPU)
				continue
			}
			since, ok := freeSince[e.GPU]
			if !ok {
				since = now
				freeSince[e.GPU] = now
			}
			if started != nil || !e.Window.Contains(now) {
				continue
			}
			idle := e.IdleAfter.Duration
			if idle <= 0 {
				idle = DefaultIdleAfter
			}
			// A lease too large for the card would be refused on every
			// pass. Leave its idle clock for the next engine on it.
			if now.Sub(since) < idle || backgroundUp(st, e) || fit.SizeBlock(view, e) != "" || g.startCooling(e.Name, now) || !g.backgroundFits(e, available) {
				continue
			}
			cards := node.CardsOf(st, e.GPU)
			if slices.ContainsFunc(cards, func(card string) bool { return starting[card] != nil }) {
				continue
			}
			// Give queued work on these cards one turn once the idle
			// timer expires. A refused workflow stays queued but must
			// not keep an idle engine out forever.
			if slices.ContainsFunc(cards, func(card string) bool {
				return queued[card] != "" && (busy || queued[card] != offered[card])
			}) {
				continue
			}
			if slices.ContainsFunc(cards, func(card string) bool { return queued[card] != "" }) {
				submit = false // Start between attempts at the same workflow.
				offered = nil
			}
			done := make(chan struct{})
			for _, card := range cards {
				starting[card] = done
			}
			g.log().Info("the card is free; starting a background engine", "engine", e.Name, "gpu", e.GPU, "free_for", now.Sub(since).Round(time.Second))
			started = e
			go func() {
				defer close(done)
				sctx, cancel := context.WithTimeout(ctx, g.ready())
				defer cancel()
				if err := g.ensure(sctx, e, false); err != nil {
					g.log().Warn("background engine did not start", "engine", e.Name, "err", err)
				}
			}()
		}
		if started != nil {
			delete(freeSince, started.GPU)
		}
		if submit && g.submitting.CompareAndSwap(false, true) {
			offered = queued
			go func() {
				defer g.submitting.Store(false)
				g.submitDeferred(ctx)
			}()
		}
	}
}

// deferredCards names the newest pending job on each card. Keep all the
// cards of a split engine reserved while a submission is in flight.
func (g *Gateway) deferredCards(st *proto.Status, busy bool) map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	book := g.book()
	if book == nil {
		return nil
	}
	var queued map[string]string
	for _, job := range book.Jobs {
		if job.Prompt != "" {
			continue
		}
		e := g.engineByName(job.Engine)
		if !queuesComfy(e) || (!busy && !fit.CardFree(node.View(st, e.GPU))) {
			continue
		}
		if queued == nil {
			queued = make(map[string]string)
		}
		for _, card := range node.CardsOf(st, e.GPU) {
			queued[card] = job.ID
		}
	}
	return queued
}

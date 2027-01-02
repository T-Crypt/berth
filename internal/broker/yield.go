// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Yield tells the run of every leased engine named engine (by name or group)
// that its job has let go of the card from inside, for d, or that it has
// taken it back when d is not positive (#299). A ComfyUI job that waits on an
// LLM never reaches its job boundary, so a drain for that LLM waits on the
// job while the job waits on the drain. While the yield lasts, a drain finds
// the job at its boundary and parks or stops the engine as it would there.
// The broker's books do not move on the yield: the card read after the park
// still decides what is free (rule 1). It answers the leases it told.
func (b *Broker) Yield(engine string, d time.Duration) ([]string, error) {
	return YieldAll([]*Broker{b}, engine, d)
}

// YieldAll checks every matching lease before telling any run. A single
// multi-card lease refuses the whole group, even on a different card.
func YieldAll(cards []*Broker, engine string, d time.Duration) ([]string, error) {
	// Take the same lock order as a multi-card grant. Keep the caller's
	// order for the reply, with the IDs sorted on each card.
	sorted := slices.Clone(cards)
	slices.SortFunc(sorted, func(a, b *Broker) int { return strings.Compare(a.cfg.Card, b.cfg.Card) })
	targets := make(map[*Broker][]*lease, len(cards))
	for _, b := range sorted {
		if _, seen := targets[b]; seen {
			continue
		}
		targets[b] = nil
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, l := range b.leases {
			// A parked or parking lease hears the end too: its run must stop
			// counting the job as at its boundary before the job runs again.
			endingWake := d <= 0 && l.awaitingGrant()
			if l.pid == 0 || (l.state != active && l.state != draining && l.state != parking && l.state != parked && !endingWake) ||
				(l.engine != engine && l.group != engine) {
				continue
			}
			if l.gang != nil {
				// A share cannot park yet, so a drain that skipped the job
				// boundary would stop the engine mid-job.
				return nil, fmt.Errorf("%w: %s runs on several cards, and a lease on several cards cannot park, so it cannot yield", ErrRefused, engine)
			}
			targets[b] = append(targets[b], l)
		}
	}
	var ids []string
	for _, b := range cards {
		if runs := targets[b]; len(runs) != 0 {
			ids = append(ids, b.tellYield(runs, engine, d)...)
			delete(targets, b)
		}
	}
	if len(ids) == 0 {
		return nil, notFound(fmt.Sprintf("no running engine named %s under a lease", engine))
	}
	return ids, nil
}

func (b *Broker) tellYield(runs []*lease, engine string, d time.Duration) []string {
	ids := make([]string, 0, len(runs))
	for _, l := range runs {
		select {
		case <-l.yieldCh:
		default:
		}
		l.yieldCh <- d
		ids = append(ids, l.id)
	}
	slices.Sort(ids)
	if d > 0 {
		b.log.Info("yield", "engine", engine, "for", d, "leases", ids)
	} else {
		b.log.Info("yield ended", "engine", engine, "leases", ids)
	}
	return ids
}

// Yields carries each yield for this lease's run, newest first: how long it
// lasts, or 0 when it ended.
func (l *Lease) Yields() <-chan time.Duration { return l.l.yieldCh }

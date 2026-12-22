// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"errors"
	"fmt"
	"slices"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/runs"
)

// notYet is a refusal that can change: the run asks again later. Every other
// re-attach refusal is final.
type notYet string

func (e notYet) Error() string { return string(e) }

// IsNotYet is whether err refuses a re-attach only for now.
func IsNotYet(err error) bool {
	var ny notYet
	return errors.As(err, &ny)
}

// loadedMin is the card memory that shows a whole-card engine has loaded
// something, not only opened a driver context.
const loadedMin = 512 * gpu.MiB

// neverLeased is whether the run of pid has no proof that a daemon ever
// leased it the card. A run that found no berthd says so in its record, and
// a run with no readable record says nothing. A run that names parked
// weights or an open lend got them under a lease. b.mu must not be held.
func (b *Broker) neverLeased(r Request, pid int, start uint64) bool {
	if b.cfg.RunsDir == "" || r.Training || r.Parked || r.LendID != "" {
		return false
	}
	rec, ok := runs.Read(b.cfg.RunsDir, pid)
	return !ok || rec.Start != start || rec.Reason == runs.ReasonStart
}

// offCard says why a run that never had a lease cannot get one on its word
// that it is on the card, "" when the card agrees. Such a run started while
// no berthd answered, so nothing checked that its engine fits (#300). The
// lease is right when the engine already holds the memory, or when the card
// has room for the rest. Without this check the board shows a lease with no
// memory behind it, and a drain stops an engine that frees nothing.
// Called with b.mu held.
func (b *Broker) offCard(r Request, pid int) string {
	now := b.now()
	if b.snap.Total == 0 && b.snap.At.IsZero() {
		return "waiting for a first GPU observation"
	}
	if why := b.observationWait(now); why != "" {
		return why
	}
	// Runs that had a lease come back first: until they do, their memory is
	// not in the lease table and the card looks emptier than it is.
	for _, rec := range b.runs {
		if rec.PID != pid && rec.Reason != runs.ReasonStart && b.dueToReattach(rec, now) {
			return "waiting for the engines that had a lease to re-attach first"
		}
	}
	containers := containerSet(r.Containers)
	mine := func(p gpu.Proc) bool {
		return procs.DescendsFrom(b.tree, p.PID, pid) || slices.Contains(containers, b.containerOf(p.PID))
	}
	var held, squat uint64
	for _, p := range b.snap.Procs {
		if mine(p) {
			held += p.Used + p.GTT
		}
	}
	for _, s := range b.squatters {
		if !mine(s.proc) {
			squat += s.proc.Used
		}
	}
	if b.snap.Used > 0 {
		// Per-process readings can add up to more than the card holds (#103),
		// so the rest of the used memory caps them, as boundSquat does.
		squat = min(squat, sat(b.snap.Used, b.snap.Baseline()+b.leaseBytes()+b.claimedBytes()+held))
	}
	var others []*lease
	var budgets uint64
	for _, l := range b.holders() {
		if l.pid == pid {
			continue // its own lease, on the way out
		}
		budgets += b.budget(l)
		if l.state != parked {
			others = append(others, l)
		}
	}
	if r.Needs == 0 {
		switch {
		case held >= loadedMin:
			return ""
		case len(others) > 0:
			return "not on the card yet; held by " + describe(others)
		case b.snap.Free < max(b.cfg.Reserve, loadedMin):
			return "not on the card yet; the card is full"
		}
		return ""
	}
	// Half of its size on the card is an engine that has loaded. The rest
	// may still grow, as it would under a lease.
	if held >= r.Needs/2 {
		return ""
	}
	share := sat(b.snap.Total, b.cfg.Reserve+b.snap.Baseline()+b.claimedBytes()+squat+budgets)
	free := sat(b.snap.Free, b.cfg.Reserve) + held
	if min(share, free) >= r.Needs {
		return ""
	}
	return fmt.Sprintf("not on the card yet; no room for the %d MiB it asks for", r.Needs/gpu.MiB)
}

// waitsForCard is offCard for one card of a run on several, "" when the run
// had a lease before.
func (b *Broker) waitsForCard(r Request, pid int, start uint64) string {
	if !b.neverLeased(r, pid, start) {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	why := b.offCard(r, pid)
	if why != "" {
		b.logNotYet(r.Engine, pid, why)
	}
	return why
}

// logNotYet logs a not-yet refusal when its reason changes: the run asks
// again every 2 s. b.mu must be held.
func (b *Broker) logNotYet(engine string, pid int, why string) {
	if b.refusedYet[pid] == why {
		return
	}
	for p := range b.refusedYet {
		if b.tree.StartTime(p) == 0 {
			delete(b.refusedYet, p)
		}
	}
	if b.refusedYet == nil {
		b.refusedYet = map[int]string{}
	}
	b.refusedYet[pid] = why
	b.log.Warn("re-attach has to wait", "engine", engine, "pid", pid, "reason", why)
}

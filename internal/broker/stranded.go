// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
)

// strandedMax is how long memory counts as on its way back after its process
// left the driver's list. The driver's total follows in about a second; past
// this, the memory is the card's baseline like any other.
const strandedMax = 5 * time.Second

// strandedMem is memory a reading still counts in the card's total although
// the process that held it is gone from the list. The driver updates the two
// at different times (#397).
type strandedMem struct {
	exits    []strandedExit
	baseline uint64 // what the total holds beside the list once every exit has settled
}

// strandedExit is what left the list in one reading. Each has its own limit,
// so later exits cannot keep an old one from settling.
type strandedExit struct {
	bytes uint64
	at    time.Time
}

// noteStranded compares a new reading with the last one. b.mu must be held,
// and b.snap must still be the last reading.
func (b *Broker) noteStranded(next gpu.Snapshot, now time.Time) {
	listed := make(map[int]bool, len(next.Procs))
	for _, p := range next.Procs {
		listed[p.PID] = true
	}
	var gone uint64
	for _, p := range b.snap.Procs {
		if !listed[p.PID] {
			gone += p.Used
		}
	}
	s := &b.stranded
	if gone > 0 {
		if len(s.exits) == 0 {
			s.baseline = b.snap.Baseline()
		}
		s.exits = append(s.exits, strandedExit{gone, now})
	}
	for len(s.exits) > 0 && now.Sub(s.exits[0].at) > strandedMax {
		// Its memory did not come back in time: it is baseline now.
		s.baseline += min(s.exits[0].bytes, sat(next.Baseline(), s.baseline))
		s.exits = s.exits[1:]
	}
	if next.Baseline() <= s.baseline {
		s.exits = nil
	}
}

// noteUnlisted adds the memory of a lease that frees although the list never
// showed all of it: an engine that ends soon after its load is in the card's
// total before it is in the list. Its baseline is the one from its grant.
// b.mu must be held, and b.snap must be the reading that frees l.
func (b *Broker) noteUnlisted(l *lease, now time.Time) {
	unseen := sat(l.needs, l.peak)
	if l.needs == 0 && l.peak == 0 {
		unseen = b.snap.Total
	}
	if unseen == 0 || b.snap.Baseline() <= l.releaseBaseline {
		return
	}
	s := &b.stranded
	if len(s.exits) == 0 || l.releaseBaseline < s.baseline {
		s.baseline = l.releaseBaseline
	}
	s.exits = append(s.exits, strandedExit{unseen, now})
}

// strandedBytes is how much of the baseline is memory on its way back. It is
// never free memory: nothing is granted against it. It only stops a drain of
// a holder for memory that the driver is about to show free.
func (b *Broker) strandedBytes() uint64 {
	var n uint64
	for _, e := range b.stranded.exits {
		n += e.bytes
	}
	return min(n, sat(b.snap.Baseline(), b.stranded.baseline))
}

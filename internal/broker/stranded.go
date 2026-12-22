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
	bytes    uint64    // what the gone processes held
	baseline uint64    // the card's baseline while they were still listed
	since    time.Time // when the last of them left the list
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
	if gone > 0 {
		if b.stranded.bytes == 0 {
			b.stranded.baseline = b.snap.Baseline()
		}
		b.stranded.bytes += gone
		b.stranded.since = now
	}
	if next.Baseline() <= b.stranded.baseline || now.Sub(b.stranded.since) > strandedMax {
		b.stranded = strandedMem{}
	}
}

// strandedBytes is how much of the baseline is memory on its way back. It is
// never free memory: nothing is granted against it. It only stops a drain of
// a holder for memory that the driver is about to show free.
func (b *Broker) strandedBytes() uint64 {
	return min(b.stranded.bytes, sat(b.snap.Baseline(), b.stranded.baseline))
}

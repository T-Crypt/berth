// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package insights

import (
	"slices"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/proto"
)

func TestRequestWindowBoundaries(t *testing.T) {
	now := time.Now()
	ages := []time.Duration{-time.Second, 5 * time.Minute, 5*time.Minute + 1, 15 * time.Minute, 15*time.Minute + 1, time.Hour, time.Hour + 1}
	rows := make([]proto.Request, len(ages))
	for i, age := range ages {
		rows[len(rows)-1-i] = proto.Request{T: now.Add(-age), Output: float64(i + 1), DurationMS: float64(i + 1)}
	}
	cols := []Col{{Window: 5 * time.Minute}, {Window: 15 * time.Minute}, {Window: time.Hour}, {}}
	want := []proto.LedgerCol{{Requests: 2, Generated: 3}, {Requests: 4, Generated: 10}, {Requests: 6, Generated: 21}, {Requests: 7, Generated: 28}}
	// An entry exactly on the cutoff counts. Keep the same behavior
	// for callers that pass rows in a different order.
	for range 2 {
		in := Compute(rows, nil, cols, now.Add(-time.Hour), now)
		if in.Requests5m != 2 || in.P50MS != 2 || in.P95MS != 4 || !slices.Equal(in.Ledger, want) {
			t.Fatalf("5m=%d p50=%v p95=%v ledger=%+v", in.Requests5m, in.P50MS, in.P95MS, in.Ledger)
		}
		slices.Reverse(rows)
	}
}

func BenchmarkRequestWindows(b *testing.B) {
	now := time.Now()
	rows := make([]proto.Request, 50000)
	for i := range rows {
		rows[i] = proto.Request{Engine: "swap", Model: "chat", Status: 200, Output: 12, Prompt: 120, Cache: 40,
			T: now.Add(-time.Duration(len(rows)-1-i) * time.Second), DurationMS: 300, DecodeTPS: 600, PrefillTPS: 2000}
	}
	cols := []Col{{Window: time.Hour}, {Window: 24 * time.Hour}, {}}
	b.ReportAllocs()
	for b.Loop() {
		Compute(rows, nil, cols, rows[0].T, now)
	}
}

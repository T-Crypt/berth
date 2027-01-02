// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package insights

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/proto"
)

func TestRecentIncludesTheNewestRowsAfterALateBatch(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	id := func(n int) string { return fmt.Sprintf("local/%d@%d", n, now.Unix()) }
	var log []proto.Request
	// One old row, a full page, then the missing requests in between.
	for _, span := range [][2]int{{1, 1}, {34, 58}, {2, 33}} {
		for n := span[0]; n <= span[1]; n++ {
			log = append(log, proto.Request{Engine: "local", ID: id(n), T: now, Output: 12})
		}
	}
	original := slices.Clone(log)
	in := Compute(log, nil, []Col{{Window: time.Hour}}, now, now)
	if !slices.Equal(original, log) || in.Ledger[0].Generated != 696 || len(in.Recent) != 50 {
		t.Fatal("history, ledger or recent window changed")
	}
	for i, row := range in.Recent {
		if row.ID != id(58-i) {
			t.Fatalf("recent[%d] = %s, want %s", i, row.ID, id(58-i))
		}
	}
}

func TestRecentKeepsEngineSlotsAndOpaqueIDs(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	row := func(engine, id string) proto.Request {
		return proto.Request{Engine: engine, ID: engine + "/" + id, T: now}
	}
	swap := func(n int) proto.Request { return row("swap", fmt.Sprintf("%d@%d", n, now.Unix())) }
	log := []proto.Request{swap(101), row("strata", "1.001"), swap(99), row("strata", "1.002"), swap(100)}
	recent := Compute(log, nil, nil, now, now).Recent
	want := []proto.Request{swap(101), log[3], swap(100), log[1], swap(99)}
	if !slices.Equal(recent, want) {
		t.Fatalf("mixed recent = %+v", recent)
	}
}

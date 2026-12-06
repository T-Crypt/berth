// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/insights"
	"github.com/T-Crypt/berth/internal/proto"
)

func modelReqs(model string, failed, ok int, now time.Time) []proto.Request {
	var reqs []proto.Request
	for i := 0; i < failed; i++ {
		reqs = append(reqs, proto.Request{Model: model, Status: 500, T: now.Add(-time.Minute)})
	}
	for i := 0; i < ok; i++ {
		reqs = append(reqs, proto.Request{Model: model, Status: 200, T: now.Add(-time.Minute)})
	}
	return reqs
}

func TestModelHealthRaisesOnceThenClears(t *testing.T) {
	now := time.Now()
	var notes []proto.Event
	note := func(e proto.Event) { notes = append(notes, e) }
	h := &modelHealth{}

	h.Tick(modelReqs("bad", 25, 5, now), now, note)
	if len(notes) != 1 || notes[0].Kind != proto.EvAlertRaised {
		t.Fatalf("first tick notes = %+v, want one alert.raised", notes)
	}
	if want := "model bad: 25 of 30 requests failed (5xx) in 10m"; notes[0].Detail != want {
		t.Errorf("detail = %q, want %q", notes[0].Detail, want)
	}

	notes = nil
	h.Tick(modelReqs("bad", 25, 5, now.Add(time.Minute)), now.Add(time.Minute), note)
	if len(notes) != 0 {
		t.Fatalf("second tick notes = %+v, want none while still over the threshold", notes)
	}

	notes = nil
	recovered := modelReqs("bad", 0, 30, now.Add(2*time.Minute))
	h.Tick(recovered, now.Add(2*time.Minute), note)
	if len(notes) != 1 || notes[0].Kind != proto.EvAlertCleared {
		t.Fatalf("recovery tick notes = %+v, want one alert.cleared", notes)
	}

	notes = nil
	h.Tick(recovered, now.Add(3*time.Minute), note)
	if len(notes) != 0 {
		t.Fatalf("tick after clearing notes = %+v, want none", notes)
	}
}

func TestModelHealthBelowMinCountDoesNotRaise(t *testing.T) {
	now := time.Now()
	var notes []proto.Event
	h := &modelHealth{}
	h.Tick(modelReqs("quiet", 10, 0, now), now, func(e proto.Event) { notes = append(notes, e) })
	if len(notes) != 0 {
		t.Fatalf("notes = %+v, want none below %d requests", notes, insights.DefaultFailureMinRequests)
	}
}

func TestModelHealthClearsOnlyTheModelThatRecovered(t *testing.T) {
	now := time.Now()
	var notes []proto.Event
	note := func(e proto.Event) { notes = append(notes, e) }
	h := &modelHealth{}

	both := append(modelReqs("a", 25, 0, now), modelReqs("b", 25, 0, now)...)
	h.Tick(both, now, note)
	if len(notes) != 2 {
		t.Fatalf("raised notes = %d, want 2", len(notes))
	}

	notes = nil
	next := append(modelReqs("a", 0, 30, now.Add(time.Minute)), modelReqs("b", 25, 5, now.Add(time.Minute))...)
	h.Tick(next, now.Add(time.Minute), note)
	if len(notes) != 1 || notes[0].Kind != proto.EvAlertCleared || !strings.Contains(notes[0].Detail, "model a") {
		t.Fatalf("recovery notes = %+v, want one alert.cleared for a", notes)
	}
	if !h.active["b"] || h.active["a"] {
		t.Fatalf("active = %v, want only b", h.active)
	}
}

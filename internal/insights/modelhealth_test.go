// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package insights

import (
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/proto"
)

func req(model string, status int, age time.Duration, now time.Time) proto.Request {
	return proto.Request{Model: model, Status: status, T: now.Add(-age)}
}

func TestFailingModelsCrossing(t *testing.T) {
	now := time.Now()
	var reqs []proto.Request
	for i := 0; i < 20; i++ {
		reqs = append(reqs, req("bad", 500, time.Minute, now))
	}
	for i := 0; i < 5; i++ {
		reqs = append(reqs, req("bad", 200, time.Minute, now))
	}
	for i := 0; i < 30; i++ {
		reqs = append(reqs, req("good", 200, time.Minute, now))
	}
	got := FailingModels(reqs, now, DefaultFailureWindow, DefaultFailureMinRequests, DefaultFailureRate)
	if len(got) != 1 || got[0].Model != "bad" || got[0].Failed != 20 || got[0].Total != 25 {
		t.Fatalf("FailingModels = %+v, want one bad 20/25", got)
	}
}

func TestFailingModelsBelowMinRequests(t *testing.T) {
	now := time.Now()
	var reqs []proto.Request
	for i := 0; i < 10; i++ {
		reqs = append(reqs, req("bad", 503, time.Minute, now))
	}
	if got := FailingModels(reqs, now, DefaultFailureWindow, DefaultFailureMinRequests, DefaultFailureRate); len(got) != 0 {
		t.Fatalf("FailingModels = %+v, want none (10 < 20 requests)", got)
	}
}

func TestFailingModelsAtThresholdIsNotAbove(t *testing.T) {
	now := time.Now()
	var reqs []proto.Request
	for i := 0; i < 10; i++ {
		reqs = append(reqs, req("half", 500, time.Minute, now))
	}
	for i := 0; i < 10; i++ {
		reqs = append(reqs, req("half", 200, time.Minute, now))
	}
	if got := FailingModels(reqs, now, DefaultFailureWindow, 20, 0.5); len(got) != 0 {
		t.Fatalf("FailingModels = %+v, want none at exactly 50%%", got)
	}
}

func TestFailingModelsOutsideWindow(t *testing.T) {
	now := time.Now()
	var reqs []proto.Request
	for i := 0; i < 20; i++ {
		reqs = append(reqs, req("recovered", 500, 20*time.Minute, now))
	}
	for i := 0; i < 5; i++ {
		reqs = append(reqs, req("recovered", 200, time.Minute, now))
	}
	if got := FailingModels(reqs, now, DefaultFailureWindow, DefaultFailureMinRequests, DefaultFailureRate); len(got) != 0 {
		t.Fatalf("FailingModels = %+v, want none; the 5xx are outside the window", got)
	}
}

func TestFailingModelsSortsByModel(t *testing.T) {
	now := time.Now()
	var reqs []proto.Request
	for _, m := range []string{"zeta", "alpha"} {
		for i := 0; i < 21; i++ {
			reqs = append(reqs, req(m, 500, time.Minute, now))
		}
	}
	got := FailingModels(reqs, now, DefaultFailureWindow, DefaultFailureMinRequests, DefaultFailureRate)
	if len(got) != 2 || got[0].Model != "alpha" || got[1].Model != "zeta" {
		t.Fatalf("FailingModels = %+v, want alpha then zeta", got)
	}
}

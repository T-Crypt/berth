// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/T-Crypt/berth/internal/engines"
	"github.com/T-Crypt/berth/internal/insights"
	"github.com/T-Crypt/berth/internal/proto"
)

// modelHealthEvery is how often the daemon checks the request log for a
// model whose requests mostly fail. The window is wider than the interval,
// so one slow minute does not clear an alert.
const modelHealthEvery = time.Minute

// modelHealth is the daemon's memory of which models are over the failure
// threshold. An alert is raised on the crossing and cleared when the model
// drops back below it, so a failing model is reported once, not every
// minute.
type modelHealth struct {
	active map[string]bool
}

// Tick compares the models in reqs against the threshold at now, calls note
// for each model that just crossed it and for each that just recovered. The
// state is in memory only.
func (h *modelHealth) Tick(reqs []proto.Request, now time.Time, note func(proto.Event)) {
	if h.active == nil {
		h.active = map[string]bool{}
	}
	failing := insights.FailingModels(reqs, now, insights.DefaultFailureWindow,
		insights.DefaultFailureMinRequests, insights.DefaultFailureRate)
	seen := make(map[string]bool, len(failing))
	for _, f := range failing {
		seen[f.Model] = true
		if h.active[f.Model] {
			continue
		}
		h.active[f.Model] = true
		note(proto.Event{Kind: proto.EvAlertRaised, Detail: fmt.Sprintf(
			"model %s: %d of %d requests failed (5xx) in %s",
			f.Model, f.Failed, f.Total, humanWindow(insights.DefaultFailureWindow))})
	}
	for model := range h.active {
		if seen[model] {
			continue
		}
		delete(h.active, model)
		// The model recovered, or it stopped getting requests: either way
		// it no longer meets the alert rule.
		note(proto.Event{Kind: proto.EvAlertCleared, Detail: fmt.Sprintf(
			"model %s: no longer over %d%% 5xx with %d or more requests in %s",
			model, int(insights.DefaultFailureRate*100), insights.DefaultFailureMinRequests,
			humanWindow(insights.DefaultFailureWindow))})
	}
}

// modelHealthLoop runs the model health check every modelHealthEvery until
// ctx is done. A nil watcher (no engine configured) has no request log, so
// nothing can cross.
func modelHealthLoop(ctx context.Context, watcher *engines.Watcher, note func(proto.Event)) {
	t := time.NewTicker(modelHealthEvery)
	defer t.Stop()
	h := &modelHealth{}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			h.Tick(watcher.Requests(now.Add(-insights.DefaultFailureWindow)), now, note)
		}
	}
}

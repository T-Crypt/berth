// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package engines

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/T-Crypt/berth/internal/insights"
	"github.com/T-Crypt/berth/internal/proto"
)

// The request log: what the engines say each request did, kept 24 h in
// memory (by design for now). It is what the KPIs, the token
// ledger and the leaderboard are computed from.
const (
	keepRequests = 24 * time.Hour
	maxRequests  = 50000
)

// Insights is computed at most once per insightsEvery: every status read
// inside it gets the last result. With no new request or generation sample
// the result stands for insightsIdle, since only the time windows moved.
const (
	insightsEvery = 5 * time.Second
	insightsIdle  = time.Minute
)

// Only the watcher needs the capture ID to tell apart two requests
// with the same number and second. It stays out of the public log.
type loggedRequest struct {
	proto.Request
	capture string
}

type activityHead struct {
	ID        json.Number `json:"id"`
	Capture   string      `json:"capture_id"`
	Timestamp time.Time   `json:"timestamp"`
}

type activityPage struct {
	TotalPages int `json:"total_pages"`
	Data       []struct {
		activityHead
		Route  string `json:"route"`
		Model  string `json:"model"`
		Status int    `json:"resp_status_code"`
		Tokens struct {
			Cache    float64 `json:"cache_tokens"`
			Draft    float64 `json:"draft_tokens"`
			DraftAcc float64 `json:"draft_acc_tokens"`
			Input    float64 `json:"input_tokens"`
			Output   float64 `json:"output_tokens"`
			Prefill  float64 `json:"prompt_per_second"`
			Decode   float64 `json:"tokens_per_second"`
		} `json:"tokens"`
		DurationMS float64 `json:"duration_ms"`
	} `json:"data"`
}

func (w *Watcher) readActivityPage(ctx context.Context, url string) (activityPage, error) {
	var page activityPage
	b, err := w.get(ctx, url)
	if err != nil {
		return page, err
	}
	if err := json.Unmarshal(b, &page); err != nil {
		return page, fmt.Errorf("/api/metrics/activity: %w", err)
	}
	return page, nil
}

// With no reference on either side the original number and second
// remain the only way to recognize the same request.
func differentCaptures(a, b string) bool { return a != "" && b != "" && a != b }

// llama-swap lists requests newest first. The previous head marks the
// overlap. Otherwise pin the next read below the last ID so new arrivals
// cannot shift the page boundary.
func (p activityPage) before(prev activityHead) int64 {
	if p.TotalPages < 2 || len(p.Data) == 0 {
		return 0
	}
	for _, d := range p.Data {
		if d.ID == prev.ID && d.Timestamp.Equal(prev.Timestamp) && !differentCaptures(d.Capture, prev.Capture) {
			return 0
		}
	}
	last, err := p.Data[len(p.Data)-1].ID.Int64()
	if err != nil || last <= 1 {
		return 0
	}
	return last - 1
}

// activity reads llama-swap's per-request log and adds the ones not seen yet.
func (w *Watcher) activity(ctx context.Context, engine, base string) error {
	// Share one HTTP time budget across the activity reads.
	if timeout := w.client().Timeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	url := base + "/api/metrics/activity"
	r, err := w.readActivityPage(ctx, url)
	if err != nil {
		return err
	}
	w.mu.Lock()
	prev := w.swapHead[engine]
	w.mu.Unlock()
	last, _ := prev.ID.Int64()
	cutoff := time.Now().Add(-keepRequests).UTC().Format(time.RFC3339)
	for before := r.before(prev); before > 0 && len(r.Data) < maxRequests; {
		// Ask for just enough to include the previous head. If the
		// counter reset, a reused ID with another timestamp won't stop us.
		limit := int64(min(999, maxRequests-len(r.Data)))
		if last > 0 && before >= last {
			limit = min(limit, before-last+1)
		}
		extra := fmt.Sprintf("%s?limit=%d&max_id=%d&start=%s", url, limit, before, cutoff)
		var older activityPage
		older, err = w.readActivityPage(ctx, extra)
		if err != nil {
			break
		}
		r.Data = append(r.Data, older.Data...)
		next := older.before(prev)
		if next >= before { // server ignored max_id
			break
		}
		before = next
	}
	// Keep a useful first page even if the extra read failed. Leave
	// the checkpoint in place so the next poll can retry.
	if err == nil && len(r.Data) > 0 {
		w.mu.Lock()
		if w.swapHead == nil {
			w.swapHead = map[string]activityHead{}
		}
		w.swapHead[engine] = r.Data[0].activityHead
		w.mu.Unlock()
	}
	rows := make([]loggedRequest, 0, len(r.Data))
	// llama-swap sends newest first. Feed the log oldest first so
	// its stable time sort preserves the sequence for tied seconds.
	if n := len(r.Data); n > 1 {
		first, errFirst := r.Data[0].ID.Int64()
		last, errLast := r.Data[n-1].ID.Int64()
		if errFirst == nil && errLast == nil && first > last {
			slices.Reverse(r.Data)
		}
	}
	for _, d := range r.Data {
		// -1 means the engine did not report that figure.
		k := func(v float64) float64 { return max(v, 0) }
		t := d.Tokens
		// llama-swap v269 added the route and began counting cache hits
		// in input_tokens. Older llama.cpp rows have only the fresh part
		// and keep an empty route even after a database upgrade.
		fresh, cache := k(t.Input), k(t.Cache)
		if d.Route != "" {
			fresh = k(fresh - cache)
		}
		// llama-swap starts over at 1 on a restart. Keep the ID the
		// harbor already knows unless two requests share that second.
		q := proto.Request{
			ID: engine + "/" + d.ID.String() + "@" + strconv.FormatInt(d.Timestamp.Unix(), 10), Engine: engine, Model: d.Model, T: d.Timestamp, Status: d.Status,
			Prompt: fresh + cache, Cache: cache, Output: k(t.Output),
			Draft: k(t.Draft), DraftAcc: k(t.DraftAcc),
			PrefillTPS: k(t.Prefill), DecodeTPS: k(t.Decode), DurationMS: k(d.DurationMS),
		}
		if fresh > 0 && q.PrefillTPS > 0 {
			q.PrefillMS = 1000 * fresh / q.PrefillTPS
		}
		rows = append(rows, loggedRequest{Request: q, capture: d.Capture})
	}
	w.record(rows)
	return err
}

// Most request IDs have a single capture (or none). Only two different
// captures at the same ID and second need a group.
type requestTag struct {
	capture string
	group   *requestGroup
}

type requestGroup struct {
	base     string
	captures []string
	live     int
}

// remember returns the public ID for a new row, or "" for a repeat.
func (w *Watcher) remember(id, capture string) string {
	prev, ok := w.seen[id]
	if !ok {
		w.seen[id] = requestTag{capture: capture}
		return id
	}
	// Without a capture on both sides (including older routers and
	// Strata), keep using the ID alone.
	if !differentCaptures(capture, prev.capture) {
		return ""
	}
	g := prev.group
	if g == nil {
		g = &requestGroup{base: id, captures: []string{prev.capture}, live: 1}
		prev.group = g
		w.seen[id] = prev
	}
	if slices.Contains(g.captures, capture) {
		return ""
	}
	g.captures = append(g.captures, capture)
	g.live++
	key := id + "." + strconv.Itoa(len(g.captures))
	w.seen[key] = requestTag{group: g}
	return key
}

// The cap can evict the first request while a later one in the same
// second is still present. Keep its ID reserved until the last one goes.
func (w *Watcher) forget(id string) {
	g := w.seen[id].group
	if g == nil {
		delete(w.seen, id)
		return
	}
	if id != g.base {
		delete(w.seen, id)
	}
	g.live--
	if g.live == 0 {
		delete(w.seen, g.base)
	}
}

// record adds an engine's request rows the log has not seen, keeps the log
// in time order, and drops what is past 24 h or the cap.
func (w *Watcher) record(rows []loggedRequest) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen == nil {
		w.seen = map[string]requestTag{}
		w.since = time.Now()
	}
	added := false
	for _, row := range rows {
		q := row.Request
		q.ID = w.remember(q.ID, row.capture)
		if q.ID == "" {
			continue
		}
		added = true
		w.reqs = append(w.reqs, q)
	}
	if added {
		w.insDirty = true
		sort.SliceStable(w.reqs, func(i, j int) bool { return w.reqs[i].T.Before(w.reqs[j].T) })
	}
	cut := time.Now().Add(-keepRequests)
	i := 0
	for i < len(w.reqs) && (w.reqs[i].T.Before(cut) || len(w.reqs)-i > maxRequests) {
		w.forget(w.reqs[i].ID)
		i++
	}
	w.reqs = w.reqs[i:]
}

// Insights computes the KPIs, ledger and leaderboard at now. The math is
// shared with the harbor's store (internal/insights); the node adds the
// engines' counter deltas, which the store never sees.
// The result is shared by every caller until the next compute, so callers
// only read it.
func (w *Watcher) Insights(now time.Time) *proto.Insights {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.since.IsZero() {
		return nil
	}
	if age := now.Sub(w.insAt); w.ins != nil && age >= 0 && (age < insightsEvery || !w.insDirty && age < insightsIdle) {
		return w.ins
	}
	gen := make([]insights.Gen, len(w.gen))
	for i, g := range w.gen {
		gen[i] = insights.Gen{T: g.t, Engine: g.engine, Model: g.model,
			Out: g.out, OutSec: g.outSec, Draft: g.draft, DraftAcc: g.draftAccepted}
	}
	cols := []insights.Col{{Label: "1h", Window: time.Hour}, {Label: "24h", Window: keepRequests}}
	cols = append(cols, insights.Col{Label: "since " + w.since.Format("Jan 2 15:04")})
	w.ins = insights.Compute(w.reqs, gen, cols, w.since, now)
	w.insAt, w.insDirty = now, false
	return w.ins
}

// Requests is the in-memory request log with T after since, oldest first.
// Since is the harbor's resume point: it stores the newest T it has, so an
// equal T is not resent.
func (w *Watcher) Requests(since time.Time) []proto.Request {
	if w == nil {
		return []proto.Request{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []proto.Request
	for _, q := range w.reqs {
		if q.T.After(since) {
			out = append(out, q)
		}
	}
	return out
}

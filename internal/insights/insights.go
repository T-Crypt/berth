// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

// Package insights computes the request KPIs, the token ledger and the
// leaderboard from a request log. The node runs it over its in-memory 24 h
// log; the harbor's store runs it over the same rows persisted in SQLite,
// so both views of a range agree.
package insights

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/T-Crypt/berth/internal/proto"
)

// Gen is one delta of an engine's own counters, credited to the model it
// had loaded: decode speed and draft acceptance for engines whose request
// log does not report them. The node is the only source of these.
type Gen struct {
	T           time.Time
	Engine      string
	Model       string
	Out, OutSec float64
	Draft       float64
	DraftAcc    float64
}

// Col is one ledger column: a label and the window of requests it sums,
// counted back from now; a zero window means all of the requests given.
type Col struct {
	Label  string
	Window time.Duration
}

// Compute is the KPIs, ledger and leaderboard over reqs at now. KPIs use
// fixed windows (5 m, 15 m, 1 h) regardless of the range; the ledger uses
// the given columns; the leaderboard and the recent list cover all of
// reqs.
func Compute(reqs []proto.Request, gen []Gen, cols []Col, since, now time.Time) *proto.Insights {
	in := &proto.Insights{Since: since, Ledger: []proto.LedgerCol{}, Leaderboard: []proto.BoardRow{}}
	// The node log and the harbor query both return oldest first.
	// Use a view into that slice for each window. Keep the filter for
	// callers that supply rows in a different order.
	ordered := sort.SliceIsSorted(reqs, func(i, j int) bool { return reqs[i].T.Before(reqs[j].T) })
	within := func(d time.Duration) []proto.Request {
		if ordered {
			first := sort.Search(len(reqs), func(i int) bool { return now.Sub(reqs[i].T) <= d })
			return reqs[first:]
		}
		var out []proto.Request
		for _, q := range reqs {
			if now.Sub(q.T) <= d {
				out = append(out, q)
			}
		}
		return out
	}
	last5, last15, hour := within(5*time.Minute), within(15*time.Minute), within(time.Hour)
	in.Requests5m = len(last5)
	in.RPM = float64(len(last5)) / 5

	var durs, decs, pres []float64
	var preMS float64
	var preN int
	for _, g := range gen {
		if now.Sub(g.T) <= 15*time.Minute {
			decs = append(decs, g.Out/g.OutSec)
		}
	}
	for _, q := range last15 {
		durs = append(durs, q.DurationMS)
		if q.DecodeTPS > 0 {
			decs = append(decs, q.DecodeTPS)
		}
		if q.PrefillTPS > 0 {
			pres = append(pres, q.PrefillTPS)
		}
		if q.PrefillMS > 0 {
			preMS += q.PrefillMS
			preN++
		}
	}
	in.P50MS, in.P95MS = pct(durs, 50), pct(durs, 95)
	in.DecodeTPS, in.PrefillTPS = pct(decs, 50), pct(pres, 50)
	if in.DecodeTPS > 0 {
		in.TPOTMS = 1000 / in.DecodeTPS
	}
	if preN > 0 {
		in.PrefillMS = preMS / float64(preN)
	}
	var prompt, cache, draft, acc float64
	for _, q := range hour {
		prompt += q.Prompt
		cache += q.Cache
		draft += q.Draft
		acc += q.DraftAcc
	}
	if prompt > 0 {
		in.CachePct = 100 * cache / prompt
		in.ReingestPct = 100 - in.CachePct
	}
	for _, g := range gen {
		if now.Sub(g.T) <= time.Hour {
			draft += g.Draft
			acc += g.DraftAcc
		}
	}
	if draft > 0 {
		in.MTPPct = 100 * acc / draft
	}

	for _, c := range cols {
		rs := reqs
		if c.Window > 0 {
			rs = within(c.Window)
		}
		l := proto.LedgerCol{Label: c.Label, Requests: len(rs)}
		for _, q := range rs {
			l.Generated += q.Output
			l.Cached += q.Cache
			if f := q.Prompt - q.Cache; f > 0 {
				l.Fresh += f
			}
		}
		in.Ledger = append(in.Ledger, l)
	}

	type key struct{ e, m string }
	rows := map[key]*proto.BoardRow{}
	decBy := map[key][]float64{}
	var cacheBy, draftBy, accBy = map[key]float64{}, map[key]float64{}, map[key]float64{}
	for _, q := range reqs {
		k := key{q.Engine, q.Model}
		r := rows[k]
		if r == nil {
			r = &proto.BoardRow{Engine: q.Engine, Model: q.Model}
			rows[k] = r
		}
		r.Requests++
		r.Prompt += q.Prompt
		r.Output += q.Output
		cacheBy[k] += q.Cache
		draftBy[k] += q.Draft
		accBy[k] += q.DraftAcc
		if q.DecodeTPS > 0 {
			decBy[k] = append(decBy[k], q.DecodeTPS)
		}
	}
	logged := map[key]bool{}
	for k := range rows {
		logged[k] = true
	}
	for _, g := range gen {
		k := key{g.Engine, g.Model}
		// An engine with no request log (llama.cpp) gets its row from the
		// counters alone: output and decode, with the request count unknown.
		if !logged[k] {
			if rows[k] == nil {
				rows[k] = &proto.BoardRow{Engine: g.Engine, Model: g.Model}
			}
			rows[k].Output += g.Out
		}
		decBy[k] = append(decBy[k], g.Out/g.OutSec)
		draftBy[k] += g.Draft
		accBy[k] += g.DraftAcc
	}
	for k, r := range rows {
		r.DecodeMedian = pct(decBy[k], 50)
		if r.Prompt > 0 {
			r.CachePct = 100 * cacheBy[k] / r.Prompt
		}
		if draftBy[k] > 0 {
			r.MTPPct = 100 * accBy[k] / draftBy[k]
		}
		in.Leaderboard = append(in.Leaderboard, *r)
	}
	sort.Slice(in.Leaderboard, func(i, j int) bool { return in.Leaderboard[i].Output > in.Leaderboard[j].Output })
	in.Recent = recent(reqs)
	return in
}

// recent orders tied llama-swap rows by request number before applying
// the cutoff. A page may have reached the log after a newer page, or the
// harbor may already contain rows ingested newest first.
func recent(reqs []proto.Request) []proto.Request {
	const limit = 50
	out := make([]proto.Request, 0, min(len(reqs), limit))
	for end := len(reqs); end > 0 && len(out) < limit; {
		start := end - 1
		for start > 0 && reqs[start-1].T.Equal(reqs[end-1].T) {
			start--
		}
		if start+1 == end {
			out = append(out, reqs[start])
		} else {
			out = appendTied(out, reqs[start:end], limit)
		}
		end = start
	}
	return out
}

// Preserve the slots occupied by each engine. For a large tied second,
// keep only the candidates that can fit in the remaining recent list.
func appendTied(out, rows []proto.Request, limit int) []proto.Request {
	type entry struct {
		number uint64
		index  int
	}
	take := min(len(rows), limit-len(out))
	type slots struct {
		count int
		best  []entry
	}
	byEngine := map[string]*slots{}
	for i := len(rows) - take; i < len(rows); i++ {
		engine := rows[i].Engine
		if byEngine[engine] == nil {
			byEngine[engine] = &slots{}
		}
		byEngine[engine].count++
	}
	stamp := strconv.FormatInt(rows[0].T.Unix(), 10)
	for i := range rows {
		q := &rows[i]
		group := byEngine[q.Engine]
		if group == nil {
			continue
		}
		// Only the engine/number@second form identifies a single
		// sequence. Leave opaque IDs and restart suffixes in log order.
		raw, ok := strings.CutPrefix(q.ID, q.Engine+"/")
		id, at, _ := strings.Cut(raw, "@")
		number, err := strconv.ParseUint(id, 10, 64)
		if !ok || at != stamp || err != nil || number == 0 || strings.HasPrefix(id, "0") {
			delete(byEngine, q.Engine)
			continue
		}
		j := sort.Search(len(group.best), func(j int) bool { return group.best[j].number <= number })
		if j < group.count {
			best := slices.Insert(group.best, j, entry{number, i})
			group.best = best[:min(group.count, len(best))]
		}
	}
	for i := len(rows) - 1; i >= len(rows)-take; i-- {
		q := rows[i]
		if group := byEngine[q.Engine]; group != nil {
			q = rows[group.best[0].index]
			group.best = group.best[1:]
		}
		out = append(out, q)
	}
	return out
}

// pct is the p-th percentile (nearest rank) of xs; 0 for none.
func pct(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	i := int(float64(len(s))*p/100+0.5) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(s) {
		i = len(s) - 1
	}
	return s[i]
}

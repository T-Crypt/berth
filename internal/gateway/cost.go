// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

// The gateway runs a start, so it is the one witness that sees both ends
// of it: the grant its run printed, which is when the card showed free,
// and the engine's first answer. That is the pair swapcost measures, and
// it is a pair, not a request's wait: the time behind the grant belongs
// to whoever held the card, not to the engine loading.

package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/fit"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/pagecache"
	"github.com/T-Crypt/berth/internal/swapcost"
)

// costBook returns the gateway's book of measured switch times, read from
// CostFile once per gateway; an empty CostFile keeps it in memory only.
// A file that is not a book is one WARN and an empty book: a figure the
// gateway gives is one it measured after that, not a guess carried over.
func (g *Gateway) costBook() *swapcost.Book {
	g.costOnce.Do(func() {
		b, err := swapcost.NewBook(g.CostFile)
		if err != nil {
			g.log().Warn("gateway could not read its switch-cost book; starting empty", "path", g.CostFile, "err", err)
		}
		g.costs = b
	})
	return g.costs
}

// position is where an engine sat before a start: whether its weights
// were parked in host RAM, and what share of its files the kernel page
// cache held. The tier a sample is recorded under is read from it.
type position struct {
	parked     bool
	cached     float64
	readAt     time.Time // a grant for this start cannot precede it
	answeredAt time.Time // first answer to the gateway that started the engine
}

// readPosition takes the engine's position now, at the moment its start
// is decided and before its prefetch reads begin: the node's lease table
// says whether the engine is parked, and the page cache says how much of
// its files it holds. No prefetch list, or a file whose pages cannot be
// checked, leaves the share 0: a part of the answer would be a wrong
// fraction, and cold is the honest reading of not knowing.
func (g *Gateway) readPosition(e *config.Engine) *position {
	st := g.nodeStatus()
	// A copy parked on a different card cannot resume here. Keep the
	// node-wide answer when the daemon cannot identify the cards.
	if v := node.View(st, e.GPU); v != nil {
		st = v
	}
	pos := &position{readAt: time.Now(), parked: fit.Parked(st, e.Name)}
	files, _ := prefetchFiles(e.Prefetch)
	if len(files) == 0 {
		return pos
	}
	var cached, size int64
	for _, f := range files {
		c, sz, err := pagecache.Resident(f)
		if err != nil {
			return pos
		}
		cached += c
		size += sz
	}
	if size > 0 {
		pos.cached = float64(cached) / float64(size)
	}
	return pos
}

// stampGrant reads the run's clock even when the first answer raced ahead
// of the log reader. Older grant lines only tell us when we saw them.
func (g *Gateway) stampGrant(s *started, name, line string) {
	observed := time.Now()
	_, metadata, _ := strings.Cut(line, ", ")
	field, _, _ := strings.Cut(metadata, ",")
	var stamp time.Time
	if value, ok := strings.CutPrefix(field, "at "); ok {
		stamp, _ = time.Parse(time.RFC3339Nano, value)
	}
	g.mu.Lock()
	if s.pos != nil && s.grantAt.IsZero() {
		s.grantAt = observed
		if !stamp.IsZero() && !stamp.Before(s.pos.readAt) && !stamp.After(observed) {
			s.grantAt = stamp
		}
	}
	sample := s.switchSample(name)
	g.mu.Unlock()
	if sample != nil {
		g.saveSwitch(*sample)
	}
}

// markAnswered clears the failure cooldown and keeps only the first answer.
func (g *Gateway) markAnswered(e *config.Engine, s *started) {
	g.mu.Lock()
	if !s.answered && s.pos != nil {
		s.pos.answeredAt = time.Now()
	}
	s.answered = true
	delete(g.failed, e.Name)
	sample := s.switchSample(e.Name)
	g.mu.Unlock()
	if sample != nil {
		g.saveSwitch(*sample)
	}
}

// switchSample pairs the two observations once, under g.mu. A start
// without a known initial position or a positive duration has no sample.
func (s *started) switchSample(name string) *swapcost.Sample {
	if s.recorded || s.pos == nil || s.grantAt.IsZero() || !s.pos.answeredAt.After(s.grantAt) {
		return nil
	}
	s.recorded = true
	return &swapcost.Sample{
		Engine: name,
		Tier:   swapcost.TierFor(s.pos.parked, false, s.pos.cached),
		Took:   s.pos.answeredAt.Sub(s.grantAt),
		At:     s.pos.answeredAt,
	}
}

// saveSwitch adds one measured switch to the book and writes the book to
// its file. A failed write is one WARN line: the gateway keeps serving,
// and the next recorded switch carries this one too.
func (g *Gateway) saveSwitch(s swapcost.Sample) {
	book := g.costBook()
	g.costMu.Lock()
	defer g.costMu.Unlock()
	book.Record(s)
	if err := book.Save(); err != nil {
		g.log().Warn("gateway could not save its switch-cost book", "path", g.CostFile, "err", err)
	}
}

// tierOrder is the order /v1/berth/cost answers tiers in: the book's
// four positions, nearest the card first.
var tierOrder = []swapcost.Tier{swapcost.Hot, swapcost.Warm, swapcost.Cool, swapcost.Cold}

// costReply is one engine's estimates, one per tier, times in ms. An
// estimate with known false has no samples: its took_ms is 0 and is not
// a prediction.
type costReply struct {
	Engine    string          `json:"engine"`
	Estimates []estimateReply `json:"estimates"`
}

type estimateReply struct {
	Tier    string `json:"tier"`
	TookMs  int64  `json:"took_ms"`
	Samples int    `json:"samples"`
	Known   bool   `json:"known"`
}

// cost answers what the gateway measured about starting one engine from
// each tier. An engine berth.toml does not name is a 404: the gateway
// starts what it is configured to start and has measured nothing else.
func (g *Gateway) cost(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("engine")
	if name == "" {
		apiError(w, http.StatusBadRequest, "name the engine to price: /v1/berth/cost?engine=NAME")
		return
	}
	if g.engineByName(name) == nil {
		apiError(w, http.StatusNotFound, fmt.Sprintf("no engine %q in the config", name))
		return
	}
	book := g.costBook()
	out := costReply{Engine: name, Estimates: make([]estimateReply, 0, len(tierOrder))}
	g.costMu.Lock()
	for _, tier := range tierOrder {
		es := book.Estimate(name, tier)
		out.Estimates = append(out.Estimates, estimateReply{
			Tier: string(es.Tier), TookMs: es.Took.Milliseconds(), Samples: es.Samples, Known: es.Known})
	}
	g.costMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// planReply is swapcost.Plan as the gateway serves it: one step per
// chain entry, and total_ms the sum of the known steps only. With
// unmeasured above 0 the total is a lower bound, "at least this, N
// steps unmeasured", never a promise. prefetch is per step: the engine
// to warm while that step holds the card, empty where the next step is
// the same engine or the chain ends; keep_parked lists the engines the
// chain comes back to, so the caller parks them instead of paying a
// reload.
type planReply struct {
	Steps      []stepReply `json:"steps"`
	TotalMs    int64       `json:"total_ms"`
	Unmeasured int         `json:"unmeasured"`
	Prefetch   []string    `json:"prefetch"`
	KeepParked []string    `json:"keep_parked"`
}

type stepReply struct {
	Engine  string `json:"engine"`
	Tier    string `json:"tier"`
	TookMs  int64  `json:"took_ms"`
	Samples int    `json:"samples"`
	Known   bool   `json:"known"`
}

// plan works a declared chain out against the book: what each switch is
// likely to take, what the total is a lower bound on, which engine to
// prefetch at each step, and which engines to keep parked.
func (g *Gateway) plan(w http.ResponseWriter, r *http.Request) {
	body, ok := readLimitedBody(w, r, 1<<20, false)
	if !ok {
		return
	}
	var req struct {
		Chain []struct {
			Engine string `json:"engine"`
			Tier   string `json:"tier"`
		} `json:"chain"`
	}
	if json.Unmarshal(body, &req) != nil {
		apiError(w, http.StatusBadRequest, `the body must be JSON like {"chain":[{"engine":"NAME","tier":"cold"}]}`)
		return
	}
	if len(req.Chain) == 0 {
		apiError(w, http.StatusBadRequest, "the chain is empty: name at least one step")
		return
	}
	steps := make([]swapcost.Step, 0, len(req.Chain))
	for i, s := range req.Chain {
		switch swapcost.Tier(s.Tier) {
		case swapcost.Hot, swapcost.Warm, swapcost.Cool, swapcost.Cold:
		default:
			apiError(w, http.StatusBadRequest, fmt.Sprintf("chain step %d names tier %q: it must be hot, warm, cool or cold", i+1, s.Tier))
			return
		}
		if g.engineByName(s.Engine) == nil {
			apiError(w, http.StatusBadRequest, fmt.Sprintf("chain step %d names engine %q, which is not in the config", i+1, s.Engine))
			return
		}
		steps = append(steps, swapcost.Step{Engine: s.Engine, Tier: swapcost.Tier(s.Tier)})
	}
	book := g.costBook()
	g.costMu.Lock()
	p := book.Plan(steps, time.Now())
	g.costMu.Unlock()
	out := planReply{
		Steps:      make([]stepReply, 0, len(p.Steps)),
		TotalMs:    p.Total.Milliseconds(),
		Unmeasured: p.Unmeasured,
		Prefetch:   p.Prefetch,
		KeepParked: p.KeepParked,
	}
	for _, sc := range p.Steps {
		out.Steps = append(out.Steps, stepReply{
			Engine: sc.Step.Engine, Tier: string(sc.Step.Tier),
			TookMs: sc.Estimate.Took.Milliseconds(), Samples: sc.Estimate.Samples, Known: sc.Estimate.Known})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

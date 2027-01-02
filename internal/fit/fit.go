// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

// Package fit ranks where a request can run: which engine, by what path
// (resume from RAM, a free card, sharing, a drain, or a wait for a card
// something keeps), and what the start costs, each cost with its source. It
// reads a status and the engines' contracts and does no I/O, so a recorded
// status replays the same answer. Fit advises; the broker decides.
package fit

import (
	"fmt"
	"slices"
	"strings"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/contract"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/swapcost"
)

// Path is how an engine gets its card, cheapest first.
type Path int

const (
	Running Path = iota // its own lease holds the card: nothing to switch
	Resume              // parked in RAM: a resume puts it back
	Free                // nothing holds, uses or waits for the card
	Share               // enough room beside the current holders
	Drain               // the holder is drained first
	Blocked             // the card or the engine is out of reach
)

var pathNames = [...]string{Running: "running", Resume: "resume", Free: "free", Share: "share", Drain: "drain", Blocked: "blocked"}

func (p Path) String() string { return pathNames[p] }

// MarshalText writes the path's name.
func (p Path) MarshalText() ([]byte, error) { return []byte(p.String()), nil }

// Candidate is one engine and what it takes to bring it up.
type Candidate struct {
	Engine string `json:"engine" yaml:"engine"`
	Path   Path   `json:"path" yaml:"path"`
	Why    string `json:"why" yaml:"why"`
	// Tier is where the engine's weights sit before the start.
	Tier swapcost.Tier `json:"tier" yaml:"tier"`
	// Start is the measured switch time from Tier, unknown without samples
	// or while the card is out of reach.
	Start contract.Duration `json:"start" yaml:"start"`

	Entry *config.Engine `json:"-" yaml:"-"`
}

// Rank orders engines by path, cheapest first; engines on one path keep
// their order (berth.toml's). book is the gateway's switch book, nil for
// none: every start is then unknown.
func Rank(st *proto.Status, engines []*config.Engine, book *swapcost.Book) []Candidate {
	out := make([]Candidate, 0, len(engines))
	for _, e := range engines {
		out = append(out, candidate(st, e, book))
	}
	slices.SortStableFunc(out, func(a, b Candidate) int { return int(a.Path) - int(b.Path) })
	return out
}

func candidate(st *proto.Status, e *config.Engine, book *swapcost.Book) Candidate {
	c := Candidate{Engine: e.Name, Entry: e, Tier: swapcost.Cold}
	v := node.View(st, e.GPU)
	switch {
	case running(v, e.Name):
		c.Path, c.Tier, c.Why = Running, swapcost.Hot, "already on the card"
	case Parked(st, e.Name):
		c.Path, c.Tier, c.Why = Resume, swapcost.Warm, "parked in RAM"
	case CardFree(v):
		c.Path, c.Why = Free, "the card is free"
	case v == nil:
		c.Path, c.Why = Blocked, "berthd did not report the card"
	default:
		c.Path, c.Why = occupied(v, e)
	}
	if c.Path == Blocked {
		c.Start = contract.Duration{Source: contract.Unknown, Why: "the card is out of reach"}
		return c
	}
	if c.Path == Drain {
		if why := drainWait(v, e); why != "" {
			c.Path, c.Why = Blocked, why
			c.Start = contract.Duration{Source: contract.Unknown, Why: c.Why}
			return c
		}
	}
	for _, s := range contract.Build(e.Name, e, st, book).Switch {
		if s.Tier == c.Tier {
			c.Start = s.Took
		}
	}
	return c
}

// A whole-card start needs every active holder to yield. A sized
// request may fit beside a holder, so leave those to the broker.
func drainWait(v *proto.Status, e *config.Engine) string {
	if e.LearnSize || e.NeedsMiB.Bytes() != nil {
		return ""
	}
	want, err := broker.ParsePriority(e.RunPriority())
	if err != nil || want == broker.Hold {
		return ""
	}
	// A booking can change the priority that the engine asks for.
	booked := slices.ContainsFunc(v.Bookings, func(b proto.Booking) bool { return b.Engine == e.Name })
	for _, l := range v.Leases {
		if l.State != "active" {
			continue
		}
		if l.TurnS > 0 {
			return l.Holder() + " has its minimum turn"
		}
		if !booked && l.Priority != "" {
			if p, err := broker.ParsePriority(l.Priority); err == nil && p > want {
				return l.Holder() + " has higher priority"
			}
		}
	}
	return ""
}

// occupied ranks a cold start on a card or set of cards in use.
func occupied(v *proto.Status, e *config.Engine) (Path, string) {
	if names, ok := sizedDrains(v, e); ok {
		if len(names) == 0 {
			return Share, "fits beside the current holders"
		}
		return Drain, "drains " + strings.Join(names, " and ")
	}
	if why := OutOfReach(v); why != "" {
		return Blocked, why
	}
	return Drain, "drains " + holders(v)
}

// sizedDrains counts only the holders needed to cover each card's
// shortfall, in the order the broker reports them. A pinned holder on
// a card with enough room can stay. Without a complete plan, keep the
// ordinary ranking, including for older daemons.
func sizedDrains(v *proto.Status, e *config.Engine) ([]string, bool) {
	if e.WholeMachine || len(v.Leases) == 0 || len(v.Waiting) > 0 ||
		v.ProbeErr != "" || v.Passthrough != nil || Cordoned(v) {
		return nil, false
	}
	if e.LearnSize {
		// learn_size names one card. Its broker alone knows the peak.
		return nil, len(v.GPUs) == 1 && slices.Contains(v.GPUs[0].LearnedFit, e.Name)
	}
	needs := e.NeedsMiB.Bytes()
	if len(needs) == 0 {
		return nil, false
	}
	cards := node.CardsOf(v, e.GPU)
	if len(cards) != len(v.GPUs) || (len(needs) != 1 && len(needs) != len(cards)) {
		return nil, false
	}
	want, err := broker.ParsePriority(e.RunPriority())
	if err != nil {
		return nil, false
	}
	var names []string
	// Sizes follow the configured list, which may reverse the status order.
	for i, card := range cards {
		j := slices.IndexFunc(v.GPUs, func(g proto.GPU) bool { return g.Card == card })
		need := needs[min(i, len(needs)-1)]
		if j < 0 || need == 0 || v.GPUs[j].APU || v.GPUs[j].Passthrough != nil {
			return nil, false
		}
		room := v.GPUs[j].Shareable
		if room >= need {
			continue
		}
		// A run booking can override the requested priority.
		if slices.ContainsFunc(v.Bookings, func(b proto.Booking) bool { return b.Engine == e.Name }) {
			return nil, false
		}
		gap := need - room
		for _, l := range v.Leases {
			if l.Card != card || l.DrainBytes == 0 || l.Pinned || l.State != "active" {
				continue
			}
			p, err := broker.ParsePriority(l.Priority)
			if err != nil || p > want || want != broker.Hold && (l.TurnS > 0 || l.Booking != "") {
				continue
			}
			if name := l.Holder(); !slices.Contains(names, name) {
				names = append(names, name)
			}
			gap -= min(gap, l.DrainBytes)
			if gap == 0 {
				break
			}
		}
		if gap != 0 {
			return nil, false
		}
	}
	return names, true
}

// holders names what holds or waits for the card, for a drain's reason.
func holders(st *proto.Status) string {
	var names []string
	for _, l := range st.Leases {
		names = append(names, l.Holder())
	}
	switch {
	case len(names) > 0:
		return strings.Join(names, " and ")
	case len(st.Squatters) > 0:
		return "memory no lease accounts for"
	default:
		return "the waiters ahead"
	}
}

// running is whether a lease of the engine, or of a model in its group (a
// llama-swap's), is active on the card: a request for it needs no switch.
func running(st *proto.Status, name string) bool {
	return st != nil && slices.ContainsFunc(st.Leases, func(l proto.Lease) bool {
		return l.State == "active" && (l.Engine == name || l.Group == name)
	})
}

// Parked is whether the engine's own lease sits parked in RAM. A parked model
// behind a router (a llama-swap model under the llama-swap group) has its own
// front, which wakes it when the router forwards a request, so the router is
// never parked on its behalf.
func Parked(st *proto.Status, name string) bool {
	if st == nil {
		return false
	}
	for _, l := range st.Leases {
		if l.Engine == name && l.State == "parked" {
			return true
		}
	}
	return false
}

// Leaving is whether name's lease is giving the card back: draining, parking
// or releasing. The engine may still answer, but a request sent to it now
// lands on an engine that is about to stop.
func Leaving(st *proto.Status, name string) bool {
	if st == nil {
		return false
	}
	for _, l := range st.Leases {
		if l.Engine == name && (l.State == "draining" || l.State == "parking" || l.State == "releasing") {
			return true
		}
	}
	return false
}

// CardFree is whether nothing holds, uses or waits for the card and the card
// serves this machine. A parked lease holds it: a batch job must not evict an
// engine someone parked in RAM to come back to. A stowaway or a tracked app
// (Blender) holds memory no lease accounts for, and a start beside it is the
// collision Berth exists to prevent.
func CardFree(st *proto.Status) bool {
	if st == nil || inVM(st) || st.ProbeErr != "" ||
		len(st.Leases) > 0 || len(st.Waiting) > 0 || len(st.Squatters) > 0 || Cordoned(st) {
		return false
	}
	// Status lists every claim rule; only one matching right now is in use.
	return !slices.ContainsFunc(st.Claims, func(c proto.Claim) bool { return c.Active })
}

// OutOfReach says why nothing can start on the card now, "" when something
// can: the card is in a VM, cordoned, or a pinned lease (a game, a hold, a
// training) has it.
func OutOfReach(st *proto.Status) string {
	if st == nil {
		return ""
	}
	if inVM(st) {
		return "the card is passed through to a VM"
	}
	if Cordoned(st) {
		return "the card is cordoned"
	}
	for _, l := range st.Leases {
		if l.Pinned {
			return fmt.Sprintf("%s holds the card", l.Holder())
		}
	}
	return ""
}

// An engine needs every card in its view. The status as a whole only
// reports passthrough when all the scheduled cards are in a VM.
func inVM(st *proto.Status) bool {
	return st.Passthrough != nil || slices.ContainsFunc(st.GPUs, func(g proto.GPU) bool {
		return g.Scheduled && g.Passthrough != nil
	})
}

// Cordoned is whether a scheduled card in the status is cordoned.
func Cordoned(st *proto.Status) bool {
	return slices.ContainsFunc(st.GPUs, func(g proto.GPU) bool { return g.Scheduled && g.Cordoned })
}

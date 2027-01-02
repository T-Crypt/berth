// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

// berth stop: a person stops an engine on purpose. The daemon asks every
// active or draining lease of the engine to give the card back; each
// lease's wrapper runs the normal stop ladder, and the lease frees only
// after a card read shows its memory gone. Engines Berth never leased are
// not Berth's to stop.

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/server"
)

func runStop(c *Context) int {
	fs := c.FlagSet()
	sock := fs.String("socket", defaultSocket(), "berthd socket ($BERTH_SOCKET)")
	wait := fs.Bool("wait", false, "follow the event log until every requested lease is freed, stuck or refuses to drain")
	if code, done := c.ParseInterspersed(fs); done {
		return code
	}
	if len(c.Args) != 1 {
		return c.fail(Failf("berth stop takes one engine name").
			WithHint("usage: berth stop ENGINE [--wait]"))
	}
	engine := c.Args[0]
	conn, raw, err := server.Dial(*sock)
	if err != nil {
		return c.fail(Systemf("berthd unreachable on %s: %v", *sock, err).
			WithHint("nothing was drained: stop runs against a live berthd"))
	}
	defer raw.Close()
	if err := conn.Send(proto.Msg{Op: proto.OpStop, Engine: engine}); err != nil {
		return c.fail(Systemf("berthd on %s: %v", *sock, err))
	}
	m, err := conn.Recv()
	if err != nil {
		return c.fail(Systemf("no stop reply from berthd: %v", err))
	}
	if m.Op == proto.OpRefused {
		return c.fail(Failf("%s", m.Reason))
	}
	leases := m.Leases
	if leases == nil {
		leases = []string{}
	}
	v := stopView{engine: engine, leases: leases}
	if !*wait {
		return c.Write(v, nil)
	}
	freed, stuck, refused, e := waitOutcomes(*sock, engine, leases)
	if e != nil {
		return c.fail(e)
	}
	v.freed, v.stuck, v.refused = freed, stuck, refused
	if len(stuck) > 0 {
		return c.Write(v, Systemf("stuck: %s", strings.Join(stuck, ", ")).WithHint("%s", reclaimHint(stuck)))
	}
	if len(refused) > 0 {
		return c.Write(v, Failf("drain refused: %s still leased", strings.Join(refused, ", ")))
	}
	return c.Write(v, nil)
}

// reclaimHint says what to run for the stuck leases: one names the lease,
// many cover every stuck lease at once.
func reclaimHint(stuck []string) string {
	if len(stuck) == 1 {
		return fmt.Sprintf("berth reclaim %s --yes stops what the lease recorded", stuck[0])
	}
	return "berth reclaim --yes stops what the stuck leases recorded"
}

// waitOutcomes follows each share of the leases asked to stop. A split
// has one ID, but each card reports its own outcome.
func waitOutcomes(sock, engine string, leases []string) (freed, stuck, refused []string, err *Error) {
	conn, raw, dialErr := server.Dial(sock)
	if dialErr != nil {
		return nil, nil, nil, Systemf("berthd unreachable on %s: %v", sock, dialErr)
	}
	defer raw.Close()
	if err := conn.Send(proto.Msg{Op: proto.OpEvents, Watch: true}); err != nil {
		return nil, nil, nil, Systemf("berthd on %s: %v", sock, err)
	}
	// Follow events before reading status. Shares already gone need no
	// event, and the replay covers releases during the status read.
	st, why := contractStatus(sock)
	if st == nil {
		return nil, nil, nil, Systemf("no status from berthd while following %s: %s", engine, why)
	}
	pending := map[string]map[string]bool{}
	stuckSet, refusedSet := map[string]bool{}, map[string]bool{}
	for _, l := range st.Leases {
		if !slices.Contains(leases, l.ID) {
			continue
		}
		// Stop puts each asked lease into draining before replying. A
		// runner that already refused is active or parked again.
		if l.State == "active" || l.State == "parked" {
			refusedSet[l.ID] = true
			continue
		}
		if l.State == "stuck" {
			stuckSet[l.ID] = true
			continue
		}
		if pending[l.ID] == nil {
			pending[l.ID] = map[string]bool{}
		}
		pending[l.ID][l.Card] = true
	}
	// A single later snapshot covers every refusal already in the
	// log when the first status read finished.
	var replay *proto.Status
	for len(pending) > 0 {
		m, err := conn.Recv()
		if err != nil {
			return nil, nil, nil, Systemf("berthd went away while following %s: %v", engine, err)
		}
		if m.Op == proto.OpRefused {
			return nil, nil, nil, Systemf("%s", m.Reason)
		}
		e := m.Event
		if e == nil || (e.Kind != proto.EvFreed && e.Kind != proto.EvStuck && e.Kind != proto.EvDrainRefused) {
			continue
		}
		cards := pending[e.Lease]
		if cards == nil || (e.Card != "" && !cards[e.Card]) {
			continue
		}
		switch e.Kind {
		case proto.EvDrainRefused:
			// The same lease can refuse one stop and accept the next.
			// A replayed refusal needs a share that left draining.
			if e.Seq <= st.LastEvent || st.LastEvent == 0 {
				if replay == nil || st.LastEvent == 0 {
					replay, why = contractStatus(sock)
					if replay == nil {
						return nil, nil, nil, Systemf("no status from berthd while following %s: %s", engine, why)
					}
				}
				if !slices.ContainsFunc(replay.Leases, func(l proto.Lease) bool {
					return l.ID == e.Lease && (e.Card == "" || l.Card == e.Card) && (l.State == "active" || l.State == "parked")
				}) {
					continue
				}
			}
			refusedSet[e.Lease] = true
		case proto.EvStuck:
			stuckSet[e.Lease] = true
		}
		delete(cards, e.Card)
		// Single-card daemons can emit events without a card name.
		if len(cards) == 0 || e.Card == "" {
			delete(pending, e.Lease)
		}
	}
	for _, id := range leases {
		if stuckSet[id] {
			stuck = append(stuck, id)
		} else if refusedSet[id] {
			refused = append(refused, id)
		} else {
			freed = append(freed, id)
		}
	}
	sort.Strings(freed)
	sort.Strings(stuck)
	sort.Strings(refused)
	return freed, stuck, refused, nil
}

type stopView struct {
	engine  string
	leases  []string // the leases asked to drain
	freed   []string // --wait: the ones the card showed gone
	stuck   []string // --wait: the ones still holding memory after release
	refused []string // --wait: the ones that refused the drain
}

func (v stopView) Data() any {
	return struct {
		Engine  string   `json:"engine"`
		Leases  []string `json:"leases"`
		Freed   []string `json:"freed,omitempty"`
		Stuck   []string `json:"stuck,omitempty"`
		Refused []string `json:"refused,omitempty"`
	}{v.engine, v.leases, v.freed, v.stuck, v.refused}
}

func (v stopView) Human(c *Context, ok bool) error {
	if len(v.leases) == 0 {
		return nil
	}
	c.Printf("%s: %d lease%s asked to drain: %s\n", v.engine, len(v.leases), plural(len(v.leases)), strings.Join(v.leases, ", "))
	if len(v.freed)+len(v.stuck)+len(v.refused) == 0 {
		c.Bullet("the engine stops through its own wrapper (its job boundary, then the signals)")
		c.Bullet("the lease frees when the card shows its memory gone; --wait follows until then")
		return nil
	}
	if len(v.freed) > 0 {
		c.Bullet("%s freed: %s", c.Style.OK("freed"), strings.Join(v.freed, ", "))
	}
	if len(v.refused) > 0 {
		c.Bullet("%s: %s", c.Style.Err("refused"), strings.Join(v.refused, ", "))
	}
	if len(v.stuck) > 0 {
		c.Bullet("%s stuck: %s", c.Style.Err("stuck"), strings.Join(v.stuck, ", "))
	}
	return nil
}

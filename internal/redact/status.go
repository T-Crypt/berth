// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"slices"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

// Status is the part of proto.Status a report carries. It is a type of its
// own, so a field added to the wire stays out until it is added here.
type Status struct {
	API         int             `json:"api"`
	Version     string          `json:"version"`
	GPUs        []GPU           `json:"gpus"`
	Leases      []Lease         `json:"leases"`
	Waiting     []Lease         `json:"waiting"`
	Squatters   []Squatter      `json:"squatters"`
	Unprotected int             `json:"unprotected"`
	Engines     []Engine        `json:"engines"`
	Claims      []Claim         `json:"claims"`
	Host        *proto.Host     `json:"host,omitempty"`
	Counters    proto.Counters  `json:"counters"`
	LastEvent   uint64          `json:"last_event"`
	ProbeErr    string          `json:"probe_error,omitempty"`
	Alerts      map[string]bool `json:"alerts,omitempty"` // key -> critical
	Bookings    int             `json:"bookings"`
	ParkedBytes uint64          `json:"parked_bytes,omitempty"`
	ParkOff     bool            `json:"park_off,omitempty"`
}

// GPU is one card's reading.
type GPU struct {
	Card        string  `json:"card,omitempty"`
	Index       int     `json:"index"`
	Name        string  `json:"name"`
	Scheduled   bool    `json:"scheduled"`
	Total       uint64  `json:"total"`
	Used        uint64  `json:"used"`
	Free        uint64  `json:"free"`
	Baseline    uint64  `json:"baseline"`
	Age         float64 `json:"age_seconds"`
	Unobserved  int     `json:"unobserved_pids,omitempty"`
	APU         bool    `json:"apu,omitempty"`
	GTTTotal    uint64  `json:"gtt_total,omitempty"`
	GTTUsed     uint64  `json:"gtt_used,omitempty"`
	ProbeErr    string  `json:"probe_error,omitempty"`
	Passthrough string  `json:"passthrough,omitempty"`
	Cordoned    bool    `json:"cordoned,omitempty"`
	Util        float64 `json:"util_pct"`
	Temp        float64 `json:"temp_c"`
	Power       float64 `json:"power_w"`
}

// Lease is one lease or waiter.
type Lease struct {
	Card      string  `json:"card,omitempty"`
	ID        string  `json:"id"`
	Engine    string  `json:"engine"`
	Group     string  `json:"group,omitempty"`
	Priority  string  `json:"priority"`
	State     string  `json:"state"`
	Needs     uint64  `json:"needs"`
	PID       int     `json:"pid,omitempty"`
	GPUPIDs   []int   `json:"gpu_pids,omitempty"`
	Container int     `json:"containers,omitempty"`
	Used      uint64  `json:"used"`
	GTTUsed   uint64  `json:"gtt_used,omitempty"`
	Contested uint64  `json:"contested,omitempty"`
	Age       float64 `json:"age_seconds"`
	Pinned    bool    `json:"pinned,omitempty"`
	Training  bool    `json:"training,omitempty"`
	Parked    float64 `json:"parked_since,omitempty"`
	TurnS     float64 `json:"turn_s,omitempty"`
	Position  int     `json:"position,omitempty"`
	EstimateS float64 `json:"estimate_start_s,omitempty"`
}

// Squatter is a process with card memory and no lease. Its name is a path on
// some drivers, so it stays out.
type Squatter struct {
	Card      string  `json:"card,omitempty"`
	PID       int     `json:"pid"`
	Used      uint64  `json:"used"`
	GTTUsed   uint64  `json:"gtt_used,omitempty"`
	Run       string  `json:"unprotected_run,omitempty"`
	Container bool    `json:"container,omitempty"`
	Age       float64 `json:"age_seconds"`
}

// Engine is what an engine reports about itself, its models as a count.
type Engine struct {
	Name    string              `json:"name"`
	Type    string              `json:"type"`
	URL     string              `json:"url"`
	Up      bool                `json:"up"`
	State   string              `json:"state"`
	Error   string              `json:"error,omitempty"`
	Models  int                 `json:"models"`
	Slots   int                 `json:"slots"`
	Window  int                 `json:"window,omitempty"`
	Metrics proto.EngineMetrics `json:"metrics"`
	Age     float64             `json:"age_seconds"`
}

// Claim is one claim rule and whether it matches now.
type Claim struct {
	Name   string `json:"name"`
	Action string `json:"action"`
	Active bool   `json:"active"`
	PIDs   []int  `json:"pids,omitempty"`
	Lease  string `json:"lease,omitempty"`
	Used   uint64 `json:"used,omitempty"`
}

var leaseStates = []string{"waiting", "active", "draining", "parking", "parked", "releasing", "stuck"}

// alertKeys are the keys an alert level is kept under.
var alertKeys = []string{"queue", "ttft", "tpot", "p95", "cache", "reingest", "vram", "temp", "power", "kv", "probe", "stuck"}

// Status is berthd's status with its names, paths and addresses hidden.
func (n *Names) Status(st *proto.Status) Status {
	out := Status{API: st.API, Version: Version(st.Version), GPUs: []GPU{}, Leases: n.leases(st.Leases), Waiting: n.leases(st.Waiting),
		Squatters: []Squatter{}, Unprotected: len(st.Unprotected), Engines: []Engine{}, Claims: []Claim{}, Host: st.Host,
		Counters: st.Counters, LastEvent: st.LastEvent, ProbeErr: n.Text(st.ProbeErr), Bookings: len(st.Bookings),
		ParkedBytes: st.ParkedBytes, ParkOff: st.ParkOff}
	out.Counters.Since = st.Counters.Since.UTC() // an offset tells where the node is
	for _, g := range st.GPUs {
		x := GPU{Card: Card(g.Card), Index: g.Index, Name: GPUName(g.Name), Scheduled: g.Scheduled, Total: g.Total, Used: g.Used,
			Free: g.Free, Baseline: g.Baseline, Age: g.Age, Unobserved: len(g.UnobservedPIDs), APU: g.APU, GTTTotal: g.GTTTotal,
			GTTUsed: g.GTTUsed, ProbeErr: n.Text(g.ProbeErr), Cordoned: g.Cordoned, Util: g.Util, Temp: g.Temp, Power: g.Power}
		if g.Passthrough != nil {
			x.Passthrough = OneOf(g.Passthrough.State, proto.CardPassthrough, proto.CardDetaching)
		}
		out.GPUs = append(out.GPUs, x)
	}
	for _, s := range st.Squatters {
		out.Squatters = append(out.Squatters, Squatter{Card: Card(s.Card), PID: s.PID, Used: s.Used, GTTUsed: s.GTTUsed,
			Run: n.Name(s.Run), Container: s.Container != "", Age: s.Age})
	}
	for _, e := range st.Engines {
		out.Engines = append(out.Engines, Engine{Name: n.Name(e.Name), Type: OneOf(e.Type, config.Types...), URL: URL(e.URL),
			Up: e.Up, State: OneOf(e.State, "up", "latched", "down"), Error: n.Text(e.Error), Models: len(e.Models),
			Slots: len(e.Slots), Window: e.Window, Metrics: e.Metrics, Age: e.Age})
	}
	for _, c := range st.Claims {
		out.Claims = append(out.Claims, Claim{Name: n.Name(c.Name), Action: OneOf(c.Action, "hold", "track"), Active: c.Active,
			PIDs: c.PIDs, Lease: n.Lease(c.Lease), Used: c.Used})
	}
	if st.Alerts != nil {
		for k, level := range st.Alerts.Levels {
			if slices.Contains(alertKeys, k) {
				if out.Alerts == nil {
					out.Alerts = map[string]bool{}
				}
				out.Alerts[k] = level == "crit"
			}
		}
	}
	return out
}

func (n *Names) leases(ls []proto.Lease) []Lease {
	out := make([]Lease, 0, len(ls))
	for _, l := range ls {
		out = append(out, Lease{Card: Card(l.Card), ID: n.Lease(l.ID), Engine: n.Name(l.Engine), Group: n.Name(l.Group),
			Priority: OneOf(l.Priority, "batch", "interactive", "foreground", "hold"), State: OneOf(l.State, leaseStates...),
			Needs: l.Needs, PID: l.PID, GPUPIDs: l.GPUPIDs, Container: len(l.Containers), Used: l.Used, GTTUsed: l.GTTUsed,
			Contested: l.Contested, Age: l.Age, Pinned: l.Pinned, Training: l.Training, Parked: l.ParkedSince, TurnS: l.TurnS,
			Position: l.Position, EstimateS: l.EstimateS})
	}
	return out
}

// Event is one event of the log.
type Event struct {
	Seq    uint64    `json:"seq"`
	At     time.Time `json:"at"`
	Card   string    `json:"card,omitempty"`
	Kind   string    `json:"kind"`
	Lease  string    `json:"lease,omitempty"`
	Engine string    `json:"engine,omitempty"`
	PID    int       `json:"pid,omitempty"`
	Bytes  uint64    `json:"bytes,omitempty"`
	Detail string    `json:"detail,omitempty"`
}

// eventKinds are every kind berthd emits. TestEveryEventKindIsAllowed fails
// when proto gains one that is missing here.
var eventKinds = []string{
	proto.EvRequested, proto.EvWaiting, proto.EvGranted, proto.EvDraining, proto.EvDrainRefused, proto.EvReleased,
	proto.EvFreed, proto.EvStuck, proto.EvRefused, proto.EvReattached, proto.EvOrphaned, proto.EvQueueOverride,
	proto.EvBooked, proto.EvBookingPrio, proto.EvSquatter, proto.EvSquatterGone, proto.EvProbeFailed,
	proto.EvProbeRecovered, proto.EvAlertRaised, proto.EvAlertCleared, proto.EvJuggle, proto.EvPromoted,
	proto.EvClaimStarted, proto.EvClaimEnded, proto.EvParked, proto.EvResumed, proto.EvUnparked, proto.EvParkRefused,
	proto.EvCordoned, proto.EvUncordoned, proto.EvBatchStarted, proto.EvBatchEnded, proto.EvParkEvicted,
	proto.EvLending, proto.EvLent, proto.EvReturned, proto.EvLendFailed, proto.EvFootprint, proto.EvCardPassthrough,
	proto.EvCardReturned, proto.EvNodeStarted,
}

// Event is e with its names hidden and its detail reduced to Berth's words.
func (n *Names) Event(e proto.Event) Event {
	return Event{Seq: e.Seq, At: e.At.UTC(), Card: Card(e.Card), Kind: OneOf(e.Kind, eventKinds...), Lease: n.Lease(e.Lease),
		Engine: n.Name(e.Engine), PID: e.PID, Bytes: e.Bytes, Detail: n.Text(e.Detail)}
}

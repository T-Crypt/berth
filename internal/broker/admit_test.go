// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/runs"
)

// A run that found no berthd at its start gets a lease only when the card
// agrees that it is there, or has room for it (#300).
func TestNeverLeasedRunNeedsTheCardToAgree(t *testing.T) {
	const eng = 100
	other := gpu.Proc{PID: 300, Name: "other", Used: 23 * GiB}
	for _, tc := range []struct {
		name   string
		reason string
		req    Request
		procs  []gpu.Proc
		holder bool
		want   string // "" = leased
	}{
		{name: "sized, full card", reason: runs.ReasonStart, req: Request{Needs: 14 * GiB}, procs: []gpu.Proc{other}, want: "no room for the 14336 MiB"},
		{name: "sized, room", reason: runs.ReasonStart, req: Request{Needs: 14 * GiB}},
		{name: "sized, loaded past its size", reason: runs.ReasonStart, req: Request{Needs: 14 * GiB}, procs: []gpu.Proc{{PID: 101, Used: 15 * GiB}, {PID: 300, Used: 9 * GiB}}},
		{name: "sized, beside a budget", reason: runs.ReasonStart, req: Request{Needs: 14 * GiB}, holder: true, want: "no room"},
		{name: "whole card, full", reason: runs.ReasonStart, procs: []gpu.Proc{{PID: 300, Used: 24 * GiB}}, want: "the card is full"},
		{name: "whole card, held", reason: runs.ReasonStart, holder: true, want: "held by holder"},
		{name: "whole card, loaded", reason: runs.ReasonStart, holder: true, procs: []gpu.Proc{{PID: 101, Used: 8 * GiB}}},
		{name: "had a lease", reason: runs.ReasonLost, req: Request{Needs: 14 * GiB}, procs: []gpu.Proc{other}},
		{name: "had a lease, loss not noticed", reason: "", req: Request{Needs: 14 * GiB}, procs: []gpu.Proc{other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c, _ := setup(t, procs.Fake{Parents: map[int]int{101: eng}, Starts: map[int]uint64{eng: 1, 101: 1, 300: 1}})
			b.cfg.RunsDir = t.TempDir()
			b.cfg.ReattachWindow = time.Nanosecond
			if tc.holder {
				must(t, acquire(b, Request{Engine: "holder", Priority: Foreground, Needs: 12 * GiB}))
			}
			if _, err := runs.Write(b.cfg.RunsDir, runs.Record{Engine: "ghost", PID: eng, Start: 1, Reason: tc.reason}); err != nil {
				t.Fatal(err)
			}
			c.set(tc.procs...)
			b.Tick(context.Background())
			tc.req.Engine, tc.req.Priority = "ghost", Foreground
			_, err := b.Reattach(tc.req, eng, 1)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !IsNotYet(err) || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want a refusal for now with %q", err, tc.want)
			}
		})
	}
}

// A run with a lease before the restart comes back first: until it does, its
// memory is in nobody's budget.
func TestNeverLeasedRunWaitsForLeasedRuns(t *testing.T) {
	b, _, _ := setup(t, procs.Fake{Starts: map[int]uint64{100: 1, 200: 1}})
	b.cfg.RunsDir = t.TempDir()
	b.cfg.ReattachWindow = time.Hour
	for _, r := range []runs.Record{{Engine: "leased", PID: 200, Start: 1}, {Engine: "ghost", PID: 100, Start: 1, Reason: runs.ReasonStart}} {
		if _, err := runs.Write(b.cfg.RunsDir, r); err != nil {
			t.Fatal(err)
		}
	}
	b.Tick(context.Background())
	if _, err := b.Reattach(Request{Engine: "ghost", Needs: GiB}, 100, 1); !IsNotYet(err) {
		t.Fatalf("err = %v, want a refusal for now", err)
	}
	if _, err := b.Reattach(Request{Engine: "leased", Needs: 12 * GiB}, 200, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Reattach(Request{Engine: "ghost", Needs: GiB}, 100, 1); err != nil {
		t.Fatal(err)
	}
}

// berth run was killed and its engine still holds the card, so its lease can
// never free. A re-attach of that engine replaces the lease; the engine is
// never on the board twice.
func TestReattachReplacesALeaseNobodyHolds(t *testing.T) {
	b, c, _ := setup(t, procs.Fake{Parents: map[int]int{101: 100}, Starts: map[int]uint64{100: 1, 101: 1}})
	l := must(t, acquire(b, Request{Engine: "qwen", Priority: Foreground}))
	l.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "llama-server", Used: 14 * GiB})
	b.Tick(context.Background())
	if _, err := b.Reattach(Request{Engine: "qwen"}, 100, 1); err == nil || IsNotYet(err) {
		t.Fatalf("err = %v, want a final refusal while the lease is live", err)
	}
	l.Release() // the killed run's connection dropped
	b.Tick(context.Background())

	nl, err := b.Reattach(Request{Engine: "qwen", Priority: Foreground}, 100, 1)
	if err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	st := b.Status()
	if len(st.Leases) != 1 || st.Leases[0].ID != nl.ID() || st.Leases[0].State != "active" || len(st.Squatters) != 0 {
		t.Fatalf("leases = %+v, squatters = %+v", st.Leases, st.Squatters)
	}
	next := acquire(b, Request{Engine: "comfyui", Priority: Foreground})
	drained(t, nl)
	nl.Release()
	pending(t, next)
	c.set()
	b.Tick(context.Background())
	must(t, next)
}

// Per-process readings can exceed what the card holds (#103). They must not
// keep a run off a card that a new request would get.
func TestNeverLeasedRunIgnoresOvercountedSquatters(t *testing.T) {
	b, c, _ := setup(t, procs.Fake{Starts: map[int]uint64{100: 1, 300: 1}})
	b.cfg.RunsDir = t.TempDir()
	b.cfg.ReattachWindow = time.Nanosecond
	if _, err := runs.Write(b.cfg.RunsDir, runs.Record{Engine: "ghost", PID: 100, Start: 1, Reason: runs.ReasonStart}); err != nil {
		t.Fatal(err)
	}
	c.set(gpu.Proc{PID: 300, Name: "desktop", Used: 20 * GiB})
	c.used = 2 * GiB
	b.Tick(context.Background())
	if _, err := b.Reattach(Request{Engine: "ghost", Needs: 8 * GiB}, 100, 1); err != nil {
		t.Fatal(err)
	}
}

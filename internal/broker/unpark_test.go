// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// berth unpark and berth park off, through the lease table: unpark evicts
// only parked leases (by name or all), a running engine is never touched,
// park off refuses new parks and evicts what is parked, park on restores.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/proto"
)

func drainReason(t *testing.T, l *Lease) string {
	t.Helper()
	select {
	case why := <-l.Drains():
		return why.Reason
	default:
		t.Fatal("no drain asked of the parked lease")
	}
	return ""
}

func TestUnparkEvictsTheNamedParkedEngine(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 32*GiB, 0)
	l := warmLease(t, b, c, "ninfer", 8*GiB, 100, 101)
	if got := b.Unpark("someone-else"); len(got) != 0 {
		t.Fatalf("unpark of another engine = %v, want nothing", got)
	}
	got := b.Unpark("ninfer")
	if len(got) != 1 || got[0] != l.ID() {
		t.Fatalf("unpark = %v, want [%s]", got, l.ID())
	}
	if why := drainReason(t, l); !strings.Contains(why, "unparked by berth unpark") {
		t.Fatalf("drain reason = %q", why)
	}
	if st := b.Status(); st.Leases[0].State != "draining" {
		t.Fatalf("state = %s, want draining", st.Leases[0].State)
	}
	evs, _, _ := b.Events(0, false)
	if evs[len(evs)-1].Kind != proto.EvParkEvicted {
		t.Fatalf("last event = %+v, want park_evicted", evs[len(evs)-1])
	}
}

func TestUnparkLeavesARunningEngineAlone(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 32*GiB, 0)
	l := must(t, acquire(b, Request{Engine: "comfyui", Needs: 8 * GiB}))
	l.Attach(100)
	c.set(gpu.Proc{PID: 101, Name: "comfyui-engine", Used: 8 * GiB})
	b.Tick(context.Background())
	if got := b.Unpark(""); len(got) != 0 {
		t.Fatalf("unpark --all = %v, want nothing (the engine is active, not parked)", got)
	}
	select {
	case why := <-l.Drains():
		t.Fatalf("active lease was asked to drain: %q", why)
	default:
	}
}

func TestParkOffRefusesAndEvictsAndOnRestores(t *testing.T) {
	tree := parkTree(100, 101)
	b, c, _ := parkSetup(t, tree, 32*GiB, 0)
	l := warmLease(t, b, c, "ninfer", 8*GiB, 100, 101)
	got := b.SetParkOff(true)
	if len(got) != 1 || got[0] != l.ID() || !b.ParkOff() || !b.Status().ParkOff {
		t.Fatalf("park off = %v (off %v)", got, b.ParkOff())
	}
	if why := drainReason(t, l); !strings.Contains(why, "parking switched off") {
		t.Fatalf("drain reason = %q", why)
	}

	// A new drain while parking is off is refused a park.
	tree.Parents[102], tree.Parents[103] = 103, 1
	tree.Starts[102], tree.Starts[103] = 1, 1
	m := must(t, acquire(b, Request{Engine: "sglang", Needs: 4 * GiB}))
	m.Attach(103)
	c.set(gpu.Proc{PID: 102, Name: "sglang-engine", Used: 4 * GiB})
	b.Tick(context.Background())
	w := acquire(b, Request{Engine: "next2", Priority: Foreground})
	pending(t, w)
	drained(t, m)
	if ok, why := m.Park(); ok || !strings.Contains(why, "parking is switched off") {
		t.Fatalf("park = %v %q, want refused while off", ok, why)
	}

	if got := b.SetParkOff(false); len(got) != 0 || b.ParkOff() {
		t.Fatalf("park on = %v (off %v)", got, b.ParkOff())
	}
}

// A queued wake still belongs to the parked runner. Once it is asked
// to stop, freeing the card must not deliver a resume as well.
func TestStopWhileWaitingToWake(t *testing.T) {
	for _, kind := range []string{"stop", "unpark", "ttl", "whole machine", "whole machine outside hours"} {
		t.Run(kind, func(t *testing.T) {
			b, c, _ := parkSetup(t, parkTree(100, 101), 32*GiB, 0)
			clk := newMinClock(at2330)
			b.nowFn = clk.now
			adj := adjs(b, map[int]int{100: 0})
			l := warmLeaseAs(t, b, c, Request{Engine: "vllm", Needs: 8 * GiB, Window: night}, 100, 101)
			game := must(t, acquire(b, Request{Engine: "game", Priority: Hold, Pinned: true}))
			id, err := b.ResumeWithID("vllm", false)
			if err != nil || id == 0 {
				t.Fatal(err)
			}
			if !slices.Contains(queueOrder(b), "vllm") {
				t.Fatal("wake did not queue")
			}
			switch kind {
			case "stop":
				if ids, err := b.Stop("vllm"); err != nil || !slices.Equal(ids, []string{l.ID()}) {
					t.Fatalf("stop = %v, %v", ids, err)
				}
			case "unpark":
				if ids := b.Unpark("vllm"); !slices.Equal(ids, []string{l.ID()}) {
					t.Fatalf("unpark = %v", ids)
				}
			case "ttl":
				b.cfg.ParkTTL = time.Minute
				clk.set(at2330.Add(2 * time.Minute))
				b.Tick(t.Context())
			default:
				// The whole-machine request drains the parked runner, then
				// gives up before it stops. A release may schedule between
				// ticks, including just as the runner's window closes.
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				_, err := b.Acquire(ctx, Request{Engine: "whole", WholeMachine: true, Priority: Foreground, Wait: time.Second}, func(string) {
					if kind == "whole machine outside hours" {
						clk.set(at0730)
					}
					game.Release()
					cancel()
				})
				if !errors.Is(err, ErrRefused) {
					t.Fatalf("whole machine = %v", err)
				}
			}
			drainReason(t, l)
			wantWake(t, b, id, proto.EvRefused)
			if q := queueOrder(b); len(q) != 0 {
				t.Fatalf("after drain, queue = %v", q)
			}
			if adj[100] != parkedOOMScoreAdj {
				t.Fatalf("evicted runner's oom_score_adj = %d", adj[100])
			}
			if kind == "stop" {
				l.DrainRefused("still busy")
				if row := leaseRow(t, b, "vllm"); row.State != "parked" || row.Waking {
					t.Fatalf("refused stop: %+v", row)
				}
			}
			game.Release()
			clk.set(at2330.Add(24 * time.Hour))
			b.Tick(t.Context())
			select {
			case <-l.Resumed():
				t.Fatal("resumed a runner that was told to stop")
			default:
			}
		})
	}
}

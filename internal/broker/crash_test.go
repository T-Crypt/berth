// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
)

// lossyCard is a card whose driver can stop answering.
type lossyCard struct {
	card
	down bool
}

func (c *lossyCard) Read(ctx context.Context) (gpu.Snapshot, error) {
	if c.down {
		return gpu.Snapshot{}, errors.New("nvidia-smi: GPU is lost")
	}
	return c.card.Read(ctx)
}

func crashSetup(t *testing.T) (*Broker, *lossyCard, procs.Fake) {
	t.Helper()
	tree := procs.Fake{Starts: map[int]uint64{100: 1}}
	b, _, _ := setup(t, tree)
	c := &lossyCard{card: card{total: 24 * GiB}}
	b.probe = c
	return b, c, tree
}

func leaseStates(b *Broker) map[string]string {
	out := map[string]string{}
	for _, l := range b.Status().Leases {
		out[l.Engine] = l.State
	}
	return out
}

// Chaos scenario 10, a driver reset (#384): the driver stops answering and
// comes back with an empty process list, while the engine that lost its
// context still runs. The holder keeps its lease through all of it, and the
// waiter gets the card only once the holder has gone.
func TestChaosScenario10DriverReset(t *testing.T) {
	b, c, tree := crashSetup(t)
	a := must(t, acquire(b, Request{Engine: "a", Priority: Foreground}))
	a.Attach(100)
	c.set(gpu.Proc{PID: 100, Name: "a", Used: 20 * GiB})
	b.Tick(context.Background())

	next := acquire(b, Request{Engine: "b", Priority: Foreground})
	drained(t, a)
	c.down = true
	for range 3 {
		b.Tick(context.Background())
	}
	pending(t, next)

	c.set() // the reset wiped every context
	c.down = false
	for range 3 {
		b.Tick(context.Background())
	}
	pending(t, next)
	if got := leaseStates(b); len(got) != 1 || got["a"] != "draining" {
		t.Fatalf("leases after the reset = %v, want a alone, draining", got)
	}
	var failed, back int
	events, _, stop := b.Events(0, false)
	stop()
	for _, e := range events {
		switch e.Kind {
		case proto.EvProbeFailed:
			failed++
		case proto.EvProbeRecovered:
			back++
		}
	}
	if failed != 1 || back != 1 {
		t.Fatalf("%d probe failures and %d recoveries on record, want one of each", failed, back)
	}

	delete(tree.Starts, 100)
	a.Release()
	b.Tick(context.Background())
	must(t, next)
	if got := leaseStates(b); len(got) != 1 || got["b"] != "active" {
		t.Fatalf("leases = %v, want b alone", got)
	}
}

// Chaos scenario 11, an OOM kill (#384): the kernel kills the engine and its
// berth run together. The driver lists the dead process a little longer, and
// no waiter gets the card before that memory is gone.
func TestChaosScenario11OOMKill(t *testing.T) {
	b, c, tree := crashSetup(t)
	a := must(t, acquire(b, Request{Engine: "a", Priority: Foreground}))
	a.Attach(100)
	c.set(gpu.Proc{PID: 100, Name: "a", Used: 20 * GiB})
	b.Tick(context.Background())
	next := acquire(b, Request{Engine: "b", Priority: Batch, Wait: 5 * time.Second})
	pending(t, next)

	delete(tree.Starts, 100)
	a.Release() // berth run died with it, so its connection dropped
	for range 3 {
		b.Tick(context.Background())
	}
	pending(t, next)
	if got := leaseStates(b); got["a"] != "releasing" {
		t.Fatalf("leases = %v, want a releasing while the driver lists its memory", got)
	}

	c.set()
	b.Tick(context.Background())
	must(t, next)
	if got := leaseStates(b); len(got) != 1 || got["b"] != "active" {
		t.Fatalf("leases = %v, want b alone", got)
	}
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
)

// coResident is the card of #397: a chat model and a small embedder on
// 10 GiB, and a 500 MiB waiter that the embedder's memory covers.
func coResident(t *testing.T) (b *Broker, c *card, clock *time.Time, chat, embed *Lease) {
	t.Helper()
	b, c, _ = setup(t, procs.Fake{Starts: map[int]uint64{11: 1, 12: 1}})
	now := time.Now()
	clock = &now
	b.nowFn = func() time.Time { return *clock }
	c.total = 10240 * gpu.MiB
	b.Tick(context.Background())
	chat = must(t, acquire(b, Request{Engine: "chat", Priority: Foreground, Needs: 9100 * gpu.MiB}))
	chat.Attach(11)
	embed = must(t, acquire(b, Request{Engine: "embed", Priority: Interactive, Needs: 1100 * gpu.MiB}))
	embed.Attach(12)
	c.set(gpu.Proc{PID: 11, Used: 8985 * gpu.MiB}, gpu.Proc{PID: 12, Used: 965 * gpu.MiB})
	c.used = 9967 * gpu.MiB
	b.Tick(context.Background())
	return b, c, clock, chat, embed
}

func chatDrained(l *Lease) bool {
	select {
	case <-l.Drains():
		return true
	default:
		return false
	}
}

// #397: the embedder's process is gone, but the card's total still counts
// its memory. The waiter waits for the driver and the chat model stays.
func TestMemoryOnItsWayBackDrainsNobody(t *testing.T) {
	b, c, clock, chat, embed := coResident(t)
	probe := acquire(b, Request{Engine: "probe", Priority: Foreground, Needs: 500 * gpu.MiB})
	drained(t, embed)
	embed.Release()

	c.set(gpu.Proc{PID: 11, Used: 8985 * gpu.MiB}) // used still says 9967 MiB
	for range 2 {
		*clock = clock.Add(2 * time.Second)
		b.Tick(context.Background())
	}
	pending(t, probe) // and it is not granted on memory the driver still counts
	if chatDrained(chat) {
		t.Fatal("drained the chat model for memory the driver was about to free")
	}
	c.used = 9002 * gpu.MiB
	b.Tick(context.Background())
	must(t, probe)
	if chatDrained(chat) {
		t.Fatal("drained the chat model after the grant")
	}
}

// Memory that does not come back is baseline after strandedMax: the waiter
// is not held forever by a reading that never settles.
func TestMemoryThatStaysIsBaseline(t *testing.T) {
	b, c, clock, chat, embed := coResident(t)
	acquire(b, Request{Engine: "probe", Priority: Foreground, Needs: 500 * gpu.MiB})
	drained(t, embed)
	embed.Release()
	c.set(gpu.Proc{PID: 11, Used: 8985 * gpu.MiB})
	b.Tick(context.Background())
	if chatDrained(chat) {
		t.Fatal("drained the chat model on the first reading")
	}
	*clock = clock.Add(strandedMax + time.Second)
	b.Tick(context.Background())
	if !chatDrained(chat) {
		t.Fatal("the waiter still waits for memory the driver kept")
	}
}

// A waiter that needs the chat model's memory too does not wait for the
// driver to settle first.
func TestStrandedMemoryDoesNotDelayANeededDrain(t *testing.T) {
	b, c, _, chat, embed := coResident(t)
	embed.Release()
	c.set(gpu.Proc{PID: 11, Used: 8985 * gpu.MiB})
	b.Tick(context.Background()) // the total still counts the embedder
	acquire(b, Request{Engine: "big", Priority: Foreground, Needs: 6000 * gpu.MiB})
	drained(t, chat)
}

// Small jobs that come and go do not restart the limit for memory that an
// earlier exit left behind.
func TestLaterExitsDoNotRestartTheLimit(t *testing.T) {
	b, c, clock, chat, embed := coResident(t)
	acquire(b, Request{Engine: "probe", Priority: Foreground, Needs: 500 * gpu.MiB})
	drained(t, embed)
	embed.Release()
	model := gpu.Proc{PID: 11, Used: 8985 * gpu.MiB}
	c.set(model) // the total keeps the embedder's 965 MiB for good
	b.Tick(context.Background())
	for i := range 4 {
		*clock = clock.Add(time.Second)
		c.set(model, gpu.Proc{PID: 50 + i, Name: "job", Used: 10 * gpu.MiB})
		c.used = 9977 * gpu.MiB
		b.Tick(context.Background())
		*clock = clock.Add(time.Second)
		c.set(model)
		c.used = 9967 * gpu.MiB
		b.Tick(context.Background())
	}
	if !chatDrained(chat) {
		t.Fatal("8 s later the waiter still waits for memory the driver kept")
	}
}

// An engine that ends soon after its load is in the card's total but was
// never in the driver's list. Seen on an RTX 4090 with a 2 s poll.
func TestMemoryTheListNeverShowedDrainsNobody(t *testing.T) {
	b, c, clock, chat, embed := coResident(t)
	embed.Release()
	model := gpu.Proc{PID: 11, Used: 8985 * gpu.MiB}
	c.set(model)
	c.used = 9002 * gpu.MiB
	b.Tick(context.Background())

	late := must(t, acquire(b, Request{Engine: "embed", Priority: Interactive, Needs: 1100 * gpu.MiB}))
	late.Attach(12)
	c.used = 9967 * gpu.MiB // loaded, and the list does not show it yet
	probe := acquire(b, Request{Engine: "probe", Priority: Foreground, Needs: 500 * gpu.MiB})
	drained(t, late)
	late.Release()
	*clock = clock.Add(2 * time.Second)
	b.Tick(context.Background())
	pending(t, probe)
	if chatDrained(chat) {
		t.Fatal("drained the chat model for memory the driver was about to free")
	}
	c.used = 9002 * gpu.MiB
	b.Tick(context.Background())
	must(t, probe)
}

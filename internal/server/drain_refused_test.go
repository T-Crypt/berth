// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/server"
)

// The runner's refusal travels the lease connection: the daemon returns the
// lease to active, so a later request can still take the card. (#386)
func TestDrainRefusedOverTheSocketReturnsTheLeaseToActive(t *testing.T) {
	card := &parkCard{total: 24 << 30}
	sock, b := parkDaemon(t, card)

	holder, holderRaw, err := server.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer holderRaw.Close()
	if err := holder.Send(proto.Msg{Op: proto.OpAcquire, Engine: "tagger", Priority: "batch"}); err != nil {
		t.Fatal(err)
	}
	if g, err := holder.Recv(); err != nil || g.Op != proto.OpGranted {
		t.Fatalf("acquire = %v %v", g, err)
	}
	if err := holder.Send(proto.Msg{Op: proto.OpAttach, PID: 101}); err != nil {
		t.Fatal(err)
	}
	card.set(gpu.Proc{PID: 101, Name: "tagger", Used: 22 << 30})
	waitFor(t, "measurement", func() bool { return b.Status().Leases[0].Used == 22<<30 })

	waiter, waiterRaw, err := server.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer waiterRaw.Close()
	if err := waiter.Send(proto.Msg{Op: proto.OpAcquire, Engine: "p3", Priority: "interactive"}); err != nil {
		t.Fatal(err)
	}

	if err := holderRaw.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	m, err := holder.Recv()
	if err != nil || m.Op != proto.OpDrain {
		t.Fatalf("holder heard %v %v, want a drain", m, err)
	}
	if err := holder.Send(proto.Msg{Op: proto.OpDrainRefused, Reason: "no readable slot boundary"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the lease back to active", func() bool {
		for _, l := range b.Status().Leases {
			if l.Engine == "tagger" {
				return l.State == "active"
			}
		}
		return false
	})
}

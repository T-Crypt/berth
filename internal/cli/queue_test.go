// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/server"
	"github.com/T-Crypt/berth/internal/swapcost"
)

// ask sends one acquire over the real socket and leaves the connection open,
// so the lease holds or waits for the rest of the test.
func ask(t *testing.T, sock string, m proto.Msg) *proto.Conn {
	t.Helper()
	conn, raw, err := server.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	m.Op = proto.OpAcquire
	if err := conn.Send(m); err != nil {
		t.Fatal(err)
	}
	return conn
}

type queued struct {
	ID        string  `json:"id"`
	Engine    string  `json:"engine"`
	EstimateS float64 `json:"estimate_start_s"`
}

func queueJSON(t *testing.T, sock string) []queued {
	t.Helper()
	code, out, errOut := runCLI(t, "queue", "--socket", sock, "--format", "json")
	if code != 0 {
		t.Fatalf("berth queue: exit %d: %s", code, errOut)
	}
	var w []queued
	if err := json.Unmarshal([]byte(out), &w); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return w
}

// berth queue lists the waiters in grant order over the real wire, and bump
// and drop change that order on a real berthd.
func TestQueueAgainstADaemon(t *testing.T) {
	isolate(t)
	sock := startDaemon(t)
	holder := ask(t, sock, proto.Msg{Engine: "holder", Priority: "foreground", Pinned: true})
	if m, err := holder.Recv(); err != nil || m.Op != proto.OpGranted {
		t.Fatalf("holder: %+v, %v", m, err)
	}
	ask(t, sock, proto.Msg{Engine: "first", Priority: "interactive", Wait: 30})
	waitUntil(t, func() bool { return len(queueJSON(t, sock)) == 1 })
	ask(t, sock, proto.Msg{Engine: "second", Priority: "interactive", Wait: 30})
	waitUntil(t, func() bool { return len(queueJSON(t, sock)) == 2 })

	w := queueJSON(t, sock)
	if w[0].Engine != "first" || w[1].Engine != "second" {
		t.Fatalf("queue = %+v, want first then second", w)
	}

	code, out, errOut := runCLI(t, "queue", "bump", w[1].ID, "--socket", sock)
	if code != 0 || !strings.Contains(out, "moved to the front of its class by the operator") {
		t.Fatalf("bump (exit %d): %s %s", code, out, errOut)
	}
	if w = queueJSON(t, sock); w[0].Engine != "second" {
		t.Fatalf("after bump: %+v", w)
	}

	code, out, _ = runCLI(t, "queue", "--socket", sock)
	if code != 0 || !strings.Contains(out, "POS") || strings.Index(out, "second") > strings.Index(out, "first") {
		t.Fatalf("human list (exit %d):\n%s", code, out)
	}

	if code, _, errOut = runCLI(t, "queue", "drop", w[1].ID, "--socket", sock); code != 0 {
		t.Fatalf("drop: exit %d: %s", code, errOut)
	}
	waitUntil(t, func() bool { return len(queueJSON(t, sock)) == 1 })

	code, _, errOut = runCLI(t, "queue", "prio", w[0].ID, "hold", "--socket", sock)
	if code == 0 || !strings.Contains(errOut, "use batch, interactive or foreground") {
		t.Fatalf("prio hold (exit %d): %s", code, errOut)
	}
	code, _, errOut = runCLI(t, "queue", "bump", "nope-9", "--socket", sock)
	if code == 0 || !strings.Contains(errOut, "no waiter nope-9") {
		t.Fatalf("unknown id (exit %d): %s", code, errOut)
	}
}

// A gateway can save new measurements while the daemon and the waiters
// are already running. Both shares should see the new median.
func TestQueueUsesUpdatedSwitchCosts(t *testing.T) {
	sock, brokers := serveNode(t, "gpu0", "gpu1")
	cards := []*node.Card{{B: brokers[0]}, {B: brokers[1]}}
	ask(t, sock, proto.Msg{Engine: "holder", Card: "gpu0,gpu1", Priority: "foreground", Pinned: true})
	waitUntil(t, func() bool {
		return len(brokers[0].Status().Leases) == 1 && len(brokers[1].Status().Leases) == 1
	})
	ask(t, sock, proto.Msg{Engine: "orchard", Card: "gpu0,gpu1", Priority: "interactive", Wait: 30})
	waitUntil(t, func() bool { return len(queueJSON(t, sock)) == 2 })

	costs := switchCosts{path: filepath.Join(t.TempDir(), "swapcost.json")}
	check := func(want float64) {
		t.Helper()
		costs.refresh(cards, slog.Default())
		q := queueJSON(t, sock)
		if len(q) != 2 || q[0].EstimateS != want || q[1].EstimateS != want {
			t.Fatalf("queue = %+v, want %g seconds on each card", q, want)
		}
	}
	check(0)
	book, err := swapcost.NewBook(costs.path)
	if err != nil {
		t.Fatal(err)
	}
	save := func(d time.Duration) {
		t.Helper()
		book.Record(swapcost.Sample{Engine: "orchard", Tier: swapcost.Cold, Took: d})
		if err := book.Save(); err != nil {
			t.Fatal(err)
		}
	}
	save(45 * time.Second)
	check(45)
	save(25 * time.Second)
	check(35)
	if err := os.Remove(costs.path); err != nil {
		t.Fatal(err)
	}
	check(0)
}

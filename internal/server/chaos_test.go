// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package server_test

// Scenario 7 from contrib/chaos, against the fake GPU probe: the daemon
// restarts while an engine holds the card. The engine keeps running, is
// on record as unprotected while no daemon answers, and re-attaches to the
// next daemon; a request that arrives in between is granted nothing.

import (
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/runner"
	"github.com/T-Crypt/berth/internal/runs"
)

func TestChaosScenario7DaemonRestartMidLease(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "berth.sock")
	_, stop := daemon(t, sock, time.Hour)

	// a re-dials at its own pace, which leaves b a guaranteed turn while
	// a is still only on record.
	a, outA := launch(runner.Options{Socket: sock, Engine: "llamacpp", Priority: "foreground",
		Retry: 700 * time.Millisecond, Grace: 200 * time.Millisecond, Argv: []string{"sleep", "30"}})
	waitFor(t, "a granted", func() bool { return strings.Contains(outA.String(), "granted") })

	// berthd dies mid-lease; a keeps running, unprotected until it answers.
	stop()
	waitFor(t, "a on record", func() bool {
		return len(runs.List(runs.Dir(sock), procs.System{}.StartTime)) == 1
	})
	_, _ = daemon(t, sock, time.Hour)

	// b asks for the card while a is still due back: the re-attach window
	// holds new grants, so nothing is granted in between.
	b, outB := launch(runner.Options{Socket: sock, Engine: "comfyui", Priority: "foreground",
		Retry: 20 * time.Millisecond, Grace: 200 * time.Millisecond, Argv: []string{"true"}})
	waitFor(t, "b held by the restart window", func() bool {
		return strings.Contains(outB.String(), "waiting: next in line: berthd restarted")
	})

	// Then b takes the card the usual way: a re-attaches and b drains it
	// first. Order, not timing: b may be granted the moment a lets go.
	waitFor(t, "a re-attached", func() bool { return strings.Contains(outA.String(), "re-attached") })
	waitFor(t, "b granted", func() bool { return strings.Contains(outB.String(), "granted") })
	got := outB.String()
	if d, g := strings.Index(got, "draining llamacpp"), strings.Index(got, "granted"); d < 0 || d > g {
		t.Fatalf("b was granted without draining the re-attached a; b stderr:\n%s", got)
	}
	if code := <-a; code != 128+15 {
		t.Fatalf("a exit = %d, want 143 (SIGTERM); stderr:\n%s", code, outA.String())
	}
	if code := <-b; code != 0 {
		t.Fatalf("b exit = %d; stderr:\n%s", code, outB.String())
	}
}

// onLine runs do once, inside the write that first carries want.
type onLine struct {
	syncBuf
	want string
	do   func()
	once sync.Once
}

func (w *onLine) Write(p []byte) (int, error) {
	n, err := w.syncBuf.Write(p)
	if strings.Contains(string(p), w.want) {
		w.once.Do(w.do)
	}
	return n, err
}

// Chaos scenario 12 (#384): berthd dies after it sent a grant and before the
// engine starts. berth run prints the grant before it starts the engine, so
// the daemon is stopped inside that print. The engine starts all the same,
// and the next daemon gives nobody else the card before it is back.
func TestChaosScenario12DaemonKilledMidGrant(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "berth.sock")
	_, stop := daemon(t, sock, time.Hour)
	out := &onLine{want: "granted", do: stop}
	a := make(chan int, 1)
	go func() {
		a <- runner.Run(runner.Options{Socket: sock, Engine: "llamacpp", Priority: "foreground", Stderr: out,
			Retry: 700 * time.Millisecond, Grace: 200 * time.Millisecond, Argv: []string{"sleep", "30"}})
	}()
	waitFor(t, "a on record", func() bool {
		return len(runs.List(runs.Dir(sock), procs.System{}.StartTime)) == 1
	})

	b2, _ := daemon(t, sock, time.Hour)
	b, outB := launch(runner.Options{Socket: sock, Engine: "comfyui", Priority: "batch", Grace: 200 * time.Millisecond,
		Wait: 10 * time.Second, Argv: []string{"true"}})
	waitFor(t, "b held by the restart window", func() bool {
		return strings.Contains(outB.String(), "berthd restarted")
	})
	waitFor(t, "a re-attached", func() bool { return strings.Contains(out.String(), "re-attached llamacpp") })
	if ls := b2.Status().Leases; len(ls) != 1 || ls[0].Engine != "llamacpp" || ls[0].State != "active" {
		t.Fatalf("leases = %+v, want llamacpp alone", ls)
	}
	if strings.Contains(outB.String(), "granted") {
		t.Fatalf("b was granted beside a; b stderr:\n%s", outB.String())
	}

	_ = syscall.Kill(b2.Status().Leases[0].PID, syscall.SIGTERM)
	<-a
	if code := <-b; code != 0 {
		t.Fatalf("b exit = %d; stderr:\n%s", code, outB.String())
	}
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package runner

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A preempt ceiling ends a busy slot boundary and the drain goes on to the
// normal stop ladder, naming the waiter that needs the card.
func TestDrainPreemptCeilingEndsBusyBoundary(t *testing.T) {
	stub := &slotStub{}
	stub.busy.Store(true)
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	cmd, waited := startSleep(t)
	done := make(chan struct{})
	var logs strings.Builder

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		drain(Options{Engine: "strata", DrainSlots: srv.URL, preempt: 200 * time.Millisecond,
			Grace: 50 * time.Millisecond, Retry: 20 * time.Millisecond},
			cmd, newLine(nil), done, "game (foreground) needs the card", sayTo(&logs))
	}()

	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not end after the preempt ceiling")
	}
	if out := logs.String(); !strings.Contains(out, "draining anyway for game (foreground) needs the card") {
		t.Fatalf("no ceiling line naming the waiter; log:\n%s", out)
	}
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatal("engine survived the stop ladder after the preempt ceiling")
	}
}

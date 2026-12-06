// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package runner

// The KV snapshot waits for the park step to be passed over or refused.
// A park that succeeds keeps the KV in RAM, so the drain saves nothing.

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/park"
	"github.com/T-Crypt/berth/internal/proto"
)

// parkLine is a lease line over an in-memory connection whose peer answers
// the park request with reply, so drain drives the park step without a
// daemon.
func parkLine(t *testing.T, reply proto.Msg) *leaseLine {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	line := newLine(proto.NewConn(a))
	go func() {
		peer := proto.NewConn(b)
		for {
			m, err := peer.Recv()
			if err != nil {
				return
			}
			if m.Op == proto.OpPark {
				line.note(reply)
			}
		}
	}()
	return line
}

func nilPark(context.Context, string) error { return nil }

// A drain the broker admits to park returns without a snapshot: the engine
// keeps its KV in RAM and stays up.
func TestDrainParkSavesNothing(t *testing.T) {
	stub := &llamaStub{models: []string{"qwen3-8b"}, written: map[int]int{0: 4000, 1: 4000}}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()
	dir := t.TempDir()

	cmd, waited := startSleep(t)
	done := make(chan struct{})
	var logs strings.Builder
	adapter := park.Adapter{Park: nilPark}
	line := parkLine(t, proto.Msg{Op: proto.OpParkOK})

	drain(Options{Engine: "llama-server", DrainSlots: srv.URL, KVBase: srv.URL,
		KVDir: dir, KVBudget: 1 << 30, Grace: 50 * time.Millisecond, Retry: 20 * time.Millisecond,
		Park: &adapter},
		cmd, line, done, "test", sayTo(&logs))

	if got := stub.saveCalls(); len(got) != 0 {
		t.Fatalf("a parked engine saw saves %v; log:\n%s", got, &logs)
	}
	if !line.isParked() {
		t.Fatalf("the drain did not mark the engine parked; log:\n%s", &logs)
	}
	select {
	case <-waited:
		t.Fatalf("the parked engine was stopped; log:\n%s", &logs)
	default:
	}
}

// A park the broker refuses saves the slots, then runs the stop ladder.
func TestDrainParkRefusedSavesThenStops(t *testing.T) {
	stub := &llamaStub{models: []string{"qwen3-8b"}, written: map[int]int{0: 4000, 1: 4000}}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()
	dir := t.TempDir()

	cmd, waited := startSleep(t)
	done := make(chan struct{})
	var logs strings.Builder
	adapter := park.Adapter{Park: nilPark}
	line := parkLine(t, proto.Msg{Op: proto.OpRefused, Reason: "no RAM above the floor"})

	drain(Options{Engine: "llama-server", DrainSlots: srv.URL, KVBase: srv.URL,
		KVDir: dir, KVBudget: 1 << 30, Grace: 50 * time.Millisecond, Retry: 20 * time.Millisecond,
		Park: &adapter},
		cmd, line, done, "test", sayTo(&logs))

	if got := stub.saveCalls(); len(got) != 2 {
		t.Fatalf("saves = %v, want both idle slots; log:\n%s", got, &logs)
	}
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatalf("the engine survived a refused park; log:\n%s", &logs)
	}
}

// A drain with no park step saves as it always did.
func TestDrainNoParkSavesThenStops(t *testing.T) {
	stub := &llamaStub{models: []string{"qwen3-8b"}, written: map[int]int{0: 4000, 1: 4000}}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()
	dir := t.TempDir()

	cmd, waited := startSleep(t)
	done := make(chan struct{})
	var logs strings.Builder

	drain(Options{Engine: "llama-server", DrainSlots: srv.URL, KVBase: srv.URL,
		KVDir: dir, KVBudget: 1 << 30, Grace: 50 * time.Millisecond, Retry: 20 * time.Millisecond},
		cmd, newLine(nil), done, "test", sayTo(&logs))

	if got := stub.saveCalls(); len(got) != 2 {
		t.Fatalf("saves = %v, want both idle slots; log:\n%s", got, &logs)
	}
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatalf("the engine survived a plain drain; log:\n%s", &logs)
	}
}

// An evicted parked engine that is not checkpointed still answers its HTTP
// API, so its slots are saved before it stops.
func TestDrainEvictedParkedSavesThenStops(t *testing.T) {
	stub := &llamaStub{models: []string{"qwen3-8b"}, written: map[int]int{0: 4000, 1: 4000}}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()
	dir := t.TempDir()

	cmd, waited := startSleep(t)
	done := make(chan struct{})
	var logs strings.Builder
	adapter := park.Adapter{Park: nilPark}
	line := newLine(nil)
	line.mu.Lock()
	line.parked = true
	line.mu.Unlock()

	drain(Options{Engine: "llama-server", DrainSlots: srv.URL, KVBase: srv.URL,
		KVDir: dir, KVBudget: 1 << 30, Grace: 50 * time.Millisecond, Retry: 20 * time.Millisecond,
		Park: &adapter},
		cmd, line, done, "test", sayTo(&logs))

	if got := stub.saveCalls(); len(got) != 2 {
		t.Fatalf("saves = %v, want both idle slots; log:\n%s", got, &logs)
	}
	if !strings.Contains(logs.String(), "stopping parked llama-server instead of parking it again") {
		t.Fatalf("no stopping-parked line; log:\n%s", &logs)
	}
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatalf("the evicted engine survived; log:\n%s", &logs)
	}
}

// A checkpointed engine cannot answer a slot save while its CUDA calls are
// locked, so the drain kills it without asking.
func TestDrainCheckpointedParkedSavesNothing(t *testing.T) {
	stub := &llamaStub{models: []string{"qwen3-8b"}, written: map[int]int{0: 4000, 1: 4000}}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()
	dir := t.TempDir()

	cmd, waited := startSleep(t)
	done := make(chan struct{})
	var logs strings.Builder
	adapter := park.Adapter{Park: func(context.Context, string) error { return errors.New("unreachable") }}
	line := newLine(nil)
	line.mu.Lock()
	line.parked = true
	line.mu.Unlock()

	drain(Options{Engine: "llama-server", DrainSlots: srv.URL, KVBase: srv.URL,
		KVDir: dir, KVBudget: 1 << 30, Grace: 50 * time.Millisecond, Retry: 20 * time.Millisecond,
		Park: &adapter, Checkpoint: true},
		cmd, line, done, "test", sayTo(&logs))

	if got := stub.saveCalls(); len(got) != 0 {
		t.Fatalf("a checkpointed engine saw saves %v; log:\n%s", got, &logs)
	}
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatalf("the checkpointed engine survived; log:\n%s", &logs)
	}
	if !strings.Contains(logs.String(), "killing checkpointed llama-server") {
		t.Fatalf("no killing-checkpointed line; log:\n%s", &logs)
	}
}

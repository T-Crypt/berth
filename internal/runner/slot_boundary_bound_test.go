// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFailClosedSickSlotBoundaryRefusesAfterGrace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	done := make(chan struct{})
	defer close(done)
	logs := &strings.Builder{}
	say := func(format string, a ...any) { fmt.Fprintf(logs, format+"\n", a...) }
	result := make(chan bool, 1)
	go func() {
		result <- slotBoundaryAt(Options{FailClosed: true, Retry: time.Millisecond, Grace: 20 * time.Millisecond, Engine: "strata"}, srv.URL, done, say)
	}()
	select {
	case ok := <-result:
		if ok {
			t.Fatal("a sick boundary authorized a fail-closed unload")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a sick boundary wedged the drain forever")
	}
	if !strings.Contains(logs.String(), "drain refused") || !strings.Contains(logs.String(), "keeps its lease") {
		t.Fatalf("refused drain was not reported: %q", logs.String())
	}
}

func TestFailClosedMissingSlotBoundaryRefusesAtOnce(t *testing.T) {
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	done := make(chan struct{})
	defer close(done)
	result := make(chan bool, 1)
	go func() {
		result <- slotBoundaryAt(Options{FailClosed: true, Retry: time.Millisecond, Grace: 20 * time.Millisecond, Engine: "strata"}, srv.URL, done, func(string, ...any) {})
	}()
	select {
	case ok := <-result:
		if ok {
			t.Fatal("a slot-less engine authorized its own unload")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a slot-less engine stalled the fail-closed drain")
	}
	if n := reads.Load(); n > 1 {
		t.Fatalf("a slot-less boundary was polled %d times", n)
	}
}

func TestFailOpenMissingSlotBoundaryStillUnloads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	done := make(chan struct{})
	defer close(done)
	logs := &strings.Builder{}
	say := func(format string, a ...any) { fmt.Fprintf(logs, format+"\n", a...) }
	if !slotBoundaryAt(Options{Retry: time.Millisecond, Grace: 20 * time.Millisecond, Engine: "llama"}, srv.URL, done, say) {
		t.Fatal("the fail-open contract changed: a missing boundary must unload")
	}
	if !strings.Contains(logs.String(), "unloading anyway") {
		t.Fatalf("fail-open notice missing: %q", logs.String())
	}
}

// A fail-closed drain that refuses tells the daemon, so the lease can return
// to active instead of staying draining for good. (#386)
func TestFailClosedDrainReportsARefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	done := make(chan struct{})
	defer close(done)
	refused := make(chan string, 1)
	ok := slotBoundaryAt(Options{FailClosed: true, Retry: time.Millisecond, Grace: 20 * time.Millisecond,
		Engine: "strata", drainRefused: func(why string) { refused <- why }},
		srv.URL, done, func(string, ...any) {})
	if ok {
		t.Fatal("a slot-less engine authorized its own unload")
	}
	select {
	case why := <-refused:
		if why == "" {
			t.Fatal("the refusal carried no reason")
		}
	default:
		t.Fatal("the refused drain was not reported to the daemon")
	}
}

// A connection that is refused is a boundary not reachable yet, as at the
// start of an engine: a fail-closed drain waits and reports no refusal.
func TestFailClosedUnreachableBoundaryWaits(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := dead.URL
	dead.Close()

	done := make(chan struct{})
	refused := make(chan string, 1)
	result := make(chan bool, 1)
	go func() {
		result <- slotBoundaryAt(Options{FailClosed: true, Retry: time.Millisecond, Grace: 2 * time.Second,
			Engine: "strata", drainRefused: func(why string) {
				select {
				case refused <- why:
				default:
				}
			}}, url, done, func(string, ...any) {})
	}()
	time.Sleep(30 * time.Millisecond)
	close(done)
	select {
	case ok := <-result:
		if ok {
			t.Fatal("an unreachable boundary authorized an unload")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an unreachable boundary wedged the drain")
	}
	select {
	case why := <-refused:
		t.Fatalf("an unreachable boundary was refused instead of waited on: %q", why)
	default:
	}
}

// The reported shape: the first /slots answer is cut by the read deadline,
// the engine answers the next read. A fail-closed drain waits for that
// answer and unloads; before the fix the cut body read as "no boundary" and
// the drain refused itself.
func TestFailClosedLateSlotAnswerWaitsInsteadOfRefusing(t *testing.T) {
	old := slotsReadTimeout
	slotsReadTimeout = 30 * time.Millisecond
	defer func() { slotsReadTimeout = old }()

	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	done := make(chan struct{})
	defer close(done)
	refused := make(chan string, 1)
	logs := &strings.Builder{}
	ok := slotBoundaryAt(Options{FailClosed: true, Retry: time.Millisecond, Grace: time.Second,
		Engine: "tagger", drainRefused: func(why string) {
			select {
			case refused <- why:
			default:
			}
		}}, srv.URL, done, func(format string, a ...any) {
		fmt.Fprintf(logs, format+"\n", a...)
	})
	if !ok {
		t.Fatalf("a late first answer refused the drain: %q", logs.String())
	}
	select {
	case why := <-refused:
		t.Fatalf("the drain was refused instead of waited on: %q", why)
	default:
	}
}

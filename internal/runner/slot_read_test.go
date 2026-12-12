// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A /slots body the read deadline cuts mid-answer is a timeout, not a body
// that arrived and is not a slot list. The engine may answer the next read,
// so a fail-closed drain waits instead of refusing its own unload. (#386)
func TestSlotsBodyCutByTheDeadlineIsATimeout(t *testing.T) {
	old := slotsReadTimeout
	slotsReadTimeout = 50 * time.Millisecond
	defer func() { slotsReadTimeout = old }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond)
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()

	_, err := slotsBusy(srv.URL, "")
	if err == nil {
		t.Fatal("a body cut by the deadline was read as a slot list")
	}
	var se *slotsErr
	if !errors.As(err, &se) || !se.timeout || se.badBody {
		t.Fatalf("deadline-cut body = %+v, want a timeout", err)
	}
	if failOpen(err) {
		t.Fatalf("a deadline-cut body must not fail open: %v", err)
	}
	if slotsUnreachable(err) {
		t.Fatalf("a deadline-cut body is not an unreachable boundary: %v", err)
	}
}

// A server that answers headers and closes the body early is not a timeout:
// it is a body that arrived whole and is not a slot list.
func TestSlotsTruncatedBodyStaysBadBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "8")
		fmt.Fprint(w, `[`)
	}))
	defer srv.Close()

	_, err := slotsBusy(srv.URL, "")
	if err == nil {
		t.Fatal("a truncated body was read as a slot list")
	}
	var se *slotsErr
	if !errors.As(err, &se) || se.timeout || !se.badBody {
		t.Fatalf("truncated body = %+v, want a bad body", err)
	}
	if slotsUnreachable(err) {
		t.Fatalf("a truncated answer is not an unreachable boundary: %v", err)
	}
}

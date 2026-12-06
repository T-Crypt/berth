// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

// chatBody is a valid chat request whose prompt text is n bytes.
func chatBody(n int) []byte {
	return fmt.Appendf(nil, `{"model":"m","messages":[{"role":"user","content":%q}]}`, strings.Repeat("a", n))
}

// preflightRun calls preflight the way forward does, on a live target.
func preflightRun(g *Gateway, body []byte, engines []proto.Engine) (*httptest.ResponseRecorder, bool) {
	rec := httptest.NewRecorder()
	ok := g.preflight(context.Background(), rec, target{url: "http://small", live: true}, "m", body, engines)
	return rec, ok
}

// 400 bytes of prompt is at least 100 tokens; a 64-token window cannot take
// it, and another configured engine that serves the model is named.
func TestPreflightRefusesOverWindow(t *testing.T) {
	g := &Gateway{Engines: []config.Engine{{Name: "big", Serves: []string{"m"}}}}
	engines := []proto.Engine{{Name: "small", URL: "http://small", Up: true, Window: 64}}
	rec, ok := preflightRun(g, chatBody(400), engines)
	if ok {
		t.Fatal("preflight admitted a prompt over the window")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	got := rec.Body.String()
	for _, want := range []string{"context_exceeded", "100", "64", "big"} {
		if !strings.Contains(got, want) {
			t.Errorf("message %q does not name %q", got, want)
		}
	}
}

// The same prompt fits a 128-token window.
func TestPreflightPassesUnderWindow(t *testing.T) {
	engines := []proto.Engine{{Name: "small", URL: "http://small", Up: true, Window: 128}}
	if _, ok := preflightRun(&Gateway{}, chatBody(400), engines); !ok {
		t.Fatal("preflight refused a prompt that fits")
	}
}

// An engine that reports no window is never refused.
func TestPreflightPassesUnknownWindow(t *testing.T) {
	engines := []proto.Engine{{Name: "small", URL: "http://small", Up: true}}
	if _, ok := preflightRun(&Gateway{}, chatBody(400), engines); !ok {
		t.Fatal("preflight refused when the engine reported no window")
	}
}

// A model's own window wins over the engine's.
func TestPreflightUsesModelWindow(t *testing.T) {
	engines := []proto.Engine{{Name: "small", URL: "http://small", Up: true,
		Models: []proto.Model{{Name: "m", Window: 64}}}}
	rec, ok := preflightRun(&Gateway{}, chatBody(400), engines)
	if ok {
		t.Fatal("preflight ignored the model's window")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

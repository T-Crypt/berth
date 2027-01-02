// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

// chatBody is a valid chat request whose prompt text is n bytes.
func chatBody(n int) []byte {
	return fmt.Appendf(nil, `{"model":"m","messages":[{"role":"user","content":%q}]}`, strings.Repeat("a", n))
}

// tokenServer answers /tokenize with the given status and token count. hit
// records that it was called at all.
func tokenServer(t *testing.T, tokens, status int, hit *atomic.Bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hit != nil {
			hit.Store(true)
		}
		if r.URL.Path != "/tokenize" {
			http.NotFound(w, r)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		nums := make([]string, tokens)
		for i := range nums {
			nums[i] = "1"
		}
		fmt.Fprintf(w, `{"tokens":[%s]}`, strings.Join(nums, ","))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// preflightRun calls preflight the way forward does, on a live target at url.
func preflightRun(g *Gateway, body []byte, engines []proto.Engine, url string) (*httptest.ResponseRecorder, bool) {
	rec := httptest.NewRecorder()
	ok := g.preflight(context.Background(), rec, target{url: url, live: true}, "m", "m", body, engines, false)
	return rec, ok
}

// 400 bytes of prompt, counted as 100 tokens, does not fit a 64-token window;
// the message names the count, the window, and a configured engine that
// serves the model.
func TestPreflightRefusesOverWindow(t *testing.T) {
	srv := tokenServer(t, 100, http.StatusOK, nil)
	g := &Gateway{Engines: []config.Engine{{Name: "big", Serves: []string{"m"}}}}
	engines := []proto.Engine{{Name: "small", URL: srv.URL, Up: true, Window: 64}}
	rec, ok := preflightRun(g, chatBody(400), engines, srv.URL)
	if ok {
		t.Fatal("preflight admitted a prompt over the window")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	got := rec.Body.String()
	for _, want := range []string{"context_exceeded", "100 tokens", "64 tokens", "big"} {
		if !strings.Contains(got, want) {
			t.Errorf("message %q does not name %q", got, want)
		}
	}
}

// A larger window than the one that refused the prompt may still be
// smaller than the prompt itself.
func TestPreflightSuggestsAnEngineWithRoomForThePrompt(t *testing.T) {
	small := tokenServer(t, 100, http.StatusOK, nil)
	list := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
	}))
	defer list.Close()
	medium := list.URL + "/medium"
	g := &Gateway{Engines: []config.Engine{{Name: "medium", URL: medium, Serves: []string{"m"}}}}
	engines := []proto.Engine{
		{Name: "small", URL: small.URL, Up: true, Window: 64},
		{Name: "medium", URL: medium, Up: true, Window: 80},
		{Name: "large", URL: list.URL + "/large", Up: true, Window: 100},
	}
	for _, n := range []int{3, 2} {
		rec, ok := preflightRun(g, chatBody(400), engines[:n], small.URL)
		msg := rec.Body.String()
		if ok || rec.Code != http.StatusBadRequest || !strings.Contains(msg, "context_exceeded") {
			t.Fatalf("expected a context refusal: %s", msg)
		}
		if strings.Contains(msg, "medium") || strings.Contains(msg, "large") != (n == 3) {
			t.Errorf("wrong suggestion with %d engines: %s", n, msg)
		}
	}
}

// The same prompt, counted under the window, passes.
func TestPreflightPassesUnderWindow(t *testing.T) {
	srv := tokenServer(t, 100, http.StatusOK, nil)
	engines := []proto.Engine{{Name: "small", URL: srv.URL, Up: true, Window: 128}}
	if _, ok := preflightRun(&Gateway{}, chatBody(400), engines, srv.URL); !ok {
		t.Fatal("preflight refused a prompt that fits")
	}
}

// A prompt no longer in bytes than the window passes without a tokenize call.
func TestPreflightSkipsTokenizeWhenBytesFit(t *testing.T) {
	var hit atomic.Bool
	srv := tokenServer(t, 100, http.StatusOK, &hit)
	engines := []proto.Engine{{Name: "small", URL: srv.URL, Up: true, Window: 1000}}
	if _, ok := preflightRun(&Gateway{}, chatBody(400), engines, srv.URL); !ok {
		t.Fatal("preflight refused a prompt that fits by byte count")
	}
	if hit.Load() {
		t.Error("preflight called /tokenize when the byte count already fit")
	}
}

// A tokenize endpoint that answers 404 fails open.
func TestPreflightPassesOnTokenizeError(t *testing.T) {
	srv := tokenServer(t, 0, http.StatusNotFound, nil)
	engines := []proto.Engine{{Name: "small", URL: srv.URL, Up: true, Window: 64}}
	if _, ok := preflightRun(&Gateway{}, chatBody(400), engines, srv.URL); !ok {
		t.Fatal("preflight refused after a tokenize error")
	}
}

// An engine that reports no window is never refused and is never asked.
func TestPreflightPassesUnknownWindow(t *testing.T) {
	var hit atomic.Bool
	srv := tokenServer(t, 100, http.StatusOK, &hit)
	engines := []proto.Engine{{Name: "small", URL: srv.URL, Up: true}}
	if _, ok := preflightRun(&Gateway{}, chatBody(400), engines, srv.URL); !ok {
		t.Fatal("preflight refused when the engine reported no window")
	}
	if hit.Load() {
		t.Error("preflight called /tokenize when the window is unknown")
	}
}

// A model's own window wins over the engine's.
func TestPreflightUsesModelWindow(t *testing.T) {
	srv := tokenServer(t, 100, http.StatusOK, nil)
	engines := []proto.Engine{{Name: "small", URL: srv.URL, Up: true,
		Models: []proto.Model{{Name: "m", Window: 64}}}}
	rec, ok := preflightRun(&Gateway{}, chatBody(400), engines, srv.URL)
	if ok {
		t.Fatal("preflight ignored the model's window")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// llama-swap is counted through /upstream/<model>/tokenize.
func TestPreflightUsesLlamaSwapUpstream(t *testing.T) {
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/upstream/m/tokenize" {
			http.NotFound(w, r)
			return
		}
		hit.Store(true)
		fmt.Fprint(w, `{"tokens":[1,2,3,4,5]}`)
	}))
	t.Cleanup(srv.Close)
	g := &Gateway{Engines: []config.Engine{{Name: "swap", Type: "llama-swap", URL: srv.URL, Serves: []string{"m"}}}}
	engines := []proto.Engine{{Name: "swap", URL: srv.URL, Up: true, Window: 4}}
	rec, ok := preflightRun(g, chatBody(10), engines, srv.URL)
	if ok {
		t.Fatal("preflight admitted a prompt over the window")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !hit.Load() {
		t.Error("preflight did not call the llama-swap upstream tokenize")
	}
}

// The engine window on llama-swap is the largest window among ready
// children. It says nothing about another model on the same router.
func TestPreflightIgnoresOtherSwapModels(t *testing.T) {
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Store(true)
		fmt.Fprint(w, `{"tokens":[1,2,3,4,5]}`)
	}))
	defer srv.Close()
	g := &Gateway{Engines: []config.Engine{{Name: "swap", Type: "llama-swap", URL: srv.URL}}}
	e := proto.Engine{Name: "swap", Type: "llama-swap", URL: srv.URL, Up: true, Window: 4,
		Models: []proto.Model{{Name: "other", State: "ready", Window: 4}}}
	for _, models := range [][]proto.Model{e.Models, append(e.Models, proto.Model{Name: "m", State: "starting"})} {
		e.Models = models
		hit.Store(false)
		rec, ok := preflightRun(g, chatBody(10), []proto.Engine{e}, srv.URL)
		if !ok || hit.Load() {
			t.Errorf("used another child's window (models=%d): tokenize=%t %s", len(models), hit.Load(), rec.Body.String())
		}
	}
}

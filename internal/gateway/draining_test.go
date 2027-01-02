// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/server"
)

// liveStatusDaemon is a berthd whose status the test changes while the
// gateway reads it.
func liveStatusDaemon(t *testing.T, st *atomic.Pointer[proto.Status]) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "berth.sock")
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conn := proto.NewConn(c)
			if m, err := conn.Recv(); err == nil && m.Op == proto.OpStatus {
				_ = conn.Send(proto.Msg{Op: proto.OpStatus, Status: st.Load()})
			}
			c.Close()
		}
	}()
	return sock
}

// An engine whose lease is draining still answers, and on aphotic Strata took
// a request in the seconds it spent stopping and ended it with 0 tokens. The
// gateway holds a request for a draining engine and sends it on only once
// the lease is active again (or gone, and the engine is started anew).
func TestGatewayHoldsARequestWhileItsEngineDrains(t *testing.T) {
	const model = "qwen3.8-flash"
	var served atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprintf(w, `{"object":"list","data":[{"id":%q}]}`, model)
		case "/v1/chat/completions":
			served.Add(1)
			fmt.Fprint(w, `{"choices":[{"message":{"content":"from the engine"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer engine.Close()

	var st atomic.Pointer[proto.Status]
	up := []proto.Engine{{Name: "strata", Type: "strata", URL: engine.URL, Up: true, State: "up"}}
	st.Store(&proto.Status{Engines: up, Leases: []proto.Lease{{ID: "strata-58", Engine: "strata", Group: "strata", State: "draining"}}})
	g := &Gateway{Socket: liveStatusDaemon(t, &st), Ready: 5 * time.Second, Key: testKey,
		Engines: []config.Engine{{Name: "strata", Type: "strata", URL: engine.URL, Serves: []string{model}}}}
	gw := httptest.NewServer(g.Handler())
	defer gw.Close()

	type reply struct {
		code int
		body string
	}
	done := make(chan reply, 1)
	go func() {
		resp := call(t, "POST", gw.URL+"/v1/chat/completions", fmt.Sprintf(`{"model":%q}`, model))
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- reply{resp.StatusCode, string(b)}
	}()

	select {
	case r := <-done:
		t.Fatalf("answered while the engine drained: %d %s", r.code, r.body)
	case <-time.After(700 * time.Millisecond):
	}
	if n := served.Load(); n != 0 {
		t.Fatalf("the draining engine got %d request(s)", n)
	}

	st.Store(&proto.Status{Engines: up, Leases: []proto.Lease{{ID: "strata-58", Engine: "strata", Group: "strata", State: "active"}}})
	select {
	case r := <-done:
		if r.code != http.StatusOK || !strings.Contains(r.body, "from the engine") {
			t.Fatalf("after the drain: %d %s", r.code, r.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held request never went on after the lease was active again")
	}
	if n := served.Load(); n != 1 {
		t.Fatalf("the engine served %d request(s), want 1", n)
	}
}

// ComfyUI answers /queue while returning its card. A job sent then
// could arrive after the runner found the previous job's boundary.
func TestComfyPromptWaitsForLease(t *testing.T) {
	for _, state := range []string{"draining", "parking", "releasing"} {
		t.Run(state, func(t *testing.T) {
			var posts atomic.Int32
			engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/queue":
					fmt.Fprint(w, `{"queue_running":[],"queue_pending":[]}`)
				case "/prompt":
					posts.Add(1)
					fmt.Fprint(w, `{"prompt_id":"job"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer engine.Close()
			// The job belongs to the same worker as the UI, even when
			// another copy answers during the drain.
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"prompt_id":"other"}`)
			}))
			defer other.Close()
			var st atomic.Pointer[proto.Status]
			set := func(s string) {
				st.Store(&proto.Status{
					Engines: []proto.Engine{
						{Name: "paint", Type: "comfyui", URL: engine.URL, Up: true},
						{Name: "other", Type: "comfyui", URL: other.URL, Up: true},
					},
					Leases: []proto.Lease{{ID: "paint-1", Engine: "paint", State: s}},
				})
			}
			set(state)
			g := &Gateway{Socket: liveStatusDaemon(t, &st), Key: testKey, Engines: []config.Engine{
				{Name: "paint", Type: "comfyui", URL: engine.URL},
				{Name: "other", Type: "comfyui", URL: other.URL},
			}}
			gw := httptest.NewServer(g.Handler())
			defer gw.Close()
			defer set("active")
			req := httptest.NewRequestWithContext(t.Context(), "POST", "/prompt", strings.NewReader(`{"prompt":{}}`))
			done := make(chan string, 1)
			go func() {
				w := httptest.NewRecorder()
				g.comfyPrompt(w, req, false)
				done <- w.Body.String()
			}()
			select {
			case body := <-done:
				t.Fatalf("prompt answered while %s: %s", state, body)
			case <-time.After(leavingEvery):
			}
			if n := posts.Load(); n != 0 {
				t.Fatalf("got %d prompts while %s", n, state)
			}
			if body := readAll(call(t, "GET", gw.URL+"/queue", "")); !strings.Contains(body, "queue_running") {
				t.Fatalf("queue unavailable while %s: %s", state, body)
			}
			set("active")
			select {
			case body := <-done:
				if !strings.Contains(body, `"prompt_id":"job"`) || posts.Load() != 1 {
					t.Fatalf("after the lease settled: %s, posts %d", body, posts.Load())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("prompt never went through")
			}
		})
	}
}

// A model behind a router on gpu0 can have the name of an engine
// serving on gpu1. Only a lease on that engine's cards can hide it.
func TestLiveEngineChecksItsOwnCards(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"orchard"}]}`)
	}))
	defer backend.Close()
	var st atomic.Pointer[proto.Status]
	e := config.Engine{Name: "garden", URL: backend.URL, Type: "llamacpp", GPU: "0000:09:00.0"}
	g := &Gateway{Socket: liveStatusDaemon(t, &st), Engines: []config.Engine{e}}
	set := func(card, state string) {
		st.Store(&proto.Status{
			GPUs:    []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Addr: e.GPU, Scheduled: true}},
			Engines: []proto.Engine{{Name: e.Name, URL: e.URL, Type: e.Type, Up: true}},
			Leases:  []proto.Lease{{Card: card, Engine: e.Name, Group: "west", State: state}},
		})
	}
	for _, state := range []string{"parked", "draining"} {
		set("gpu0", state)
		if got, ok := g.resolve(t.Context(), "orchard", "gpu1"); !ok || !got.live || got.url != backend.URL {
			t.Errorf("%s on gpu0 hid the live model on gpu1", state)
		}
		set("gpu1", state)
		if _, ok := g.resolve(t.Context(), "orchard", "gpu1"); ok {
			t.Errorf("routed to a %s engine on its own card", state)
		}
	}
	set("gpu0", "draining")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := g.ensure(ctx, &e, false); err != nil {
		t.Errorf("start waited for another card: %v", err)
	}
}

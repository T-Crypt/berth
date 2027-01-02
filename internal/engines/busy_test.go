// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package engines

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

func TestBusy(t *testing.T) {
	now := time.Now()
	w := &Watcher{Engines: []config.Engine{{Name: "llama-swap"}, {Name: "comfyui"}, {Name: "strata"}, {Name: "old"}}}
	w.state = map[string]proto.Engine{
		"llama-swap": {Name: "llama-swap", Up: true, At: now,
			Models: []proto.Model{{Name: "NInfer-Qwen3.8-27B", State: "ready"}},
			Slots:  []proto.Slot{{Model: "NInfer-Qwen3.8-27B", Processing: true}}},
		"comfyui": {Name: "comfyui", Up: true, At: now, Metrics: proto.EngineMetrics{InFlightReported: true}},
		"strata":  {Name: "strata", Up: false, At: now},
		"old":     {Name: "old", Up: true, At: now.Add(-time.Hour)},
	}
	for _, c := range []struct {
		name        string
		busy, known bool
	}{
		{"llama-swap", true, true},
		{"NInfer-Qwen3.8-27B", true, true}, // a model name finds its engine
		{"comfyui", false, true},
		{"strata", false, false}, // down or loading: nobody can say it is idle
		{"old", false, false},    // stale reading
		{"nobody", false, false},
	} {
		if b, k := w.Busy(c.name); b != c.busy || k != c.known {
			t.Errorf("Busy(%q) = %v,%v want %v,%v", c.name, b, k, c.busy, c.known)
		}
	}
	w.state["comfyui"] = proto.Engine{Name: "comfyui", Up: true, At: now, Metrics: proto.EngineMetrics{Waiting: 2}}
	if b, k := w.Busy("comfyui"); !b || !k {
		t.Error("queued ComfyUI work is not busy")
	}
	w.state["llama-swap"] = proto.Engine{Name: "llama-swap", Up: true, At: now, Models: []proto.Model{{Name: "m", State: "starting"}}}
	if b, k := w.Busy("llama-swap"); !b || !k {
		t.Error("a model still loading is not busy")
	}
	var nilW *Watcher
	if b, k := nilW.Busy("x"); b || k {
		t.Error("a nil watcher claimed to know")
	}
}

// An engine whose reading carries no request-in-flight figure cannot be
// called idle: the NInfer build on aphotic answers /metrics with only its
// own ninfer_* counters and serves no /slots, so a request it is serving
// reads exactly like no request. Busy says unknown for it, and idle again
// once a reading names the in-flight count.
func TestBusyIsUnknownWithoutAnInFlightFigure(t *testing.T) {
	ninfer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprintln(w, `ninfer_requests_total{outcome="ok"} 12`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ninfer.Close()
	gauged := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprintln(w, "llamacpp:requests_processing 0")
		default:
			http.NotFound(w, r)
		}
	}))
	defer gauged.Close()

	w := &Watcher{Engines: []config.Engine{
		{Name: "old-ninfer", Type: "ninfer", URL: ninfer.URL},
		{Name: "gauged", Type: "ninfer", URL: gauged.URL},
	}}
	w.PollOnce(context.Background())
	for _, c := range []struct {
		name        string
		busy, known bool
	}{
		{"old-ninfer", false, false},
		{"gauged", false, true},
	} {
		if b, k := w.Busy(c.name); b != c.busy || k != c.known {
			t.Errorf("Busy(%q) = %v,%v want %v,%v", c.name, b, k, c.busy, c.known)
		}
	}
}

// A lease names an engine or group. An unrelated server may list a model
// of the same name before that engine has even returned its first reading.
func TestBusyPrefersTheNamedEngine(t *testing.T) {
	now := time.Now()
	idle := proto.Engine{Name: "edge", Up: true, At: now,
		Models:  []proto.Model{{Name: "chat", State: "loaded"}},
		Metrics: proto.EngineMetrics{InFlightReported: true}}
	active := proto.Engine{Name: "chat", Up: true, At: now, Metrics: proto.EngineMetrics{Processing: 1, InFlightReported: true}}
	for _, tc := range []struct {
		name          string
		first, second proto.Engine
		busy, known   bool
	}{
		{"before-first-poll", idle, proto.Engine{}, false, false},
		{"serving", idle, active, true, true},
		{"down", idle, proto.Engine{Name: "chat", At: now}, false, false},
		{"idle", proto.Engine{Name: "edge", Up: true, At: now, Models: idle.Models, Metrics: active.Metrics},
			proto.Engine{Name: "chat", Up: true, At: now, Metrics: idle.Metrics}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &Watcher{Engines: []config.Engine{{Name: "edge"}, {Name: "chat"}}, state: map[string]proto.Engine{"edge": tc.first}}
			if tc.second.Name != "" {
				w.state["chat"] = tc.second
			}
			if b, k := w.Busy("CHAT"); b != tc.busy || k != tc.known {
				t.Errorf("Busy(CHAT) = %t,%t want %t,%t", b, k, tc.busy, tc.known)
			}
		})
	}
}

// The same model is loaded on two cards. Only the copy serving on the
// holder's card can answer whether that holder is idle.
func TestBusyUsesTheReplicaOnTheCard(t *testing.T) {
	now := time.Now()
	reading := func(name string, running float64) proto.Engine {
		return proto.Engine{Name: name, At: now, Up: true, Models: []proto.Model{{Name: "chat", State: "ready"}},
			Metrics: proto.EngineMetrics{Processing: running, InFlightReported: true}}
	}
	idle := config.Engine{Name: "left", GPU: "gpu0"}
	active := config.Engine{Name: "right", GPU: "gpu2,00000000:4A:00.0"}
	for _, pair := range [][]config.Engine{{idle, active}, {active, idle}} {
		w := &Watcher{Engines: pair, state: map[string]proto.Engine{
			"left": reading("left", 0), "right": reading("right", 1),
		}}
		for _, tc := range []struct {
			card, addr  string
			busy, known bool
		}{
			{"gpu0", "", false, true},
			{"gpu2", "", true, true},
			{"gpu7", "0000:4a:00.0", true, true},
			{"gpu1", "", false, false},
		} {
			if b, k := w.BusyOn(tc.card, tc.addr)("CHAT"); b != tc.busy || k != tc.known {
				t.Errorf("%s first, %s activity = %t,%t want %t,%t", pair[0].Name, tc.card, b, k, tc.busy, tc.known)
			}
		}
	}
}

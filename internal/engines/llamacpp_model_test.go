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
)

// A llama.cpp server names its model in /props and keeps no request log.
// Berth lists the model, and its generated tokens get a leaderboard row
// from the counters, with the request count left unknown.
func TestLlamaCppModelReachesTheLeaderboard(t *testing.T) {
	out, sec := 1000.0, 10.0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprintf(w, "llamacpp:tokens_predicted_total %g\nllamacpp:tokens_predicted_seconds_total %g\nllamacpp:requests_processing 1\n", out, sec)
		case "/props":
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":32768},"model_alias":"Qwen3-8B-Q4_K_M","n_ctx":32768}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "llama", Type: "llamacpp", URL: srv.URL}}}
	w.Poll(context.Background())
	out, sec = 1500, 15
	w.Poll(context.Background())

	st := w.Snapshot()
	if len(st) != 1 || len(st[0].Models) != 1 || st[0].Models[0].Name != "Qwen3-8B-Q4_K_M" || st[0].Models[0].State != "loaded" {
		t.Fatalf("engine = %+v, want Qwen3-8B-Q4_K_M loaded", st)
	}
	in := w.Insights(time.Now())
	if in == nil || len(in.Leaderboard) != 1 {
		t.Fatalf("insights = %+v", in)
	}
	r := in.Leaderboard[0]
	if got := fmt.Sprintf("%s/%s requests=%d output=%g decode=%g", r.Engine, r.Model, r.Requests, r.Output, r.DecodeMedian); got != "llama/Qwen3-8B-Q4_K_M requests=0 output=500 decode=100" {
		t.Fatalf("row = %s", got)
	}
}

func TestLlamaRouter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" {
			switch r.URL.Path {
			case "/metrics":
				w.WriteHeader(http.StatusBadRequest)
			case "/props":
				fmt.Fprint(w, `{"role":"router","model_alias":"llama-server"}`)
			case "/v1/models":
				fmt.Fprint(w, `{"data":[{"id":"cold","status":{"value":"unloaded"}},{"id":"a+b & x","status":{"value":"loaded"}},{"id":"b","status":{"value":"loaded"}}]}`)
			default:
				t.Errorf("unexpected %s", r.URL)
			}
			return
		}
		model := r.URL.Query().Get("model")
		if (model != "a+b & x" && model != "b") || r.URL.Query().Get("autoload") != "false" {
			t.Errorf("unexpected model probe %s", r.URL)
			return
		}
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprint(w, "llamacpp:tokens_predicted_total 21\nllamacpp:requests_processing 1\n")
		case "/slots":
			fmt.Fprint(w, `[{"id":0}]`)
		case "/props":
			if model == "b" {
				fmt.Fprint(w, `{"n_ctx":8192}`)
			} else {
				fmt.Fprint(w, `{"n_ctx":4096}`)
			}
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	defer srv.Close()
	e := new(Watcher).read(t.Context(), config.Engine{Type: "llamacpp", URL: srv.URL})
	if !e.Up || len(e.Models) != 2 || e.Models[0].Name != "a+b & x" || e.Models[0].Window != 4096 || e.Window != 8192 || len(e.Slots) != 2 || e.Slots[1].Model != "b" || !e.MetricsReported || !e.Metrics.InFlightReported || e.Metrics.OutputTokens != 42 || e.Metrics.Processing != 2 {
		t.Fatalf("router = %+v", e)
	}
}

func TestLlamaRouterLiveness(t *testing.T) {
	for _, tc := range []struct {
		role, models string
		up, idle     bool
	}{
		{"single", `{"data":[]}`, false, false},
		{"router", `{}`, false, false},
		{"router", `{"data":[]}`, true, true},
		{"router", `{"data":[{"id":"gone","status":{"value":"loaded"}}]}`, true, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.RequestURI() {
			case "/metrics":
				w.WriteHeader(http.StatusBadRequest)
			case "/props":
				fmt.Fprintf(w, `{"role":%q}`, tc.role)
			case "/v1/models":
				fmt.Fprint(w, tc.models)
			default:
				http.NotFound(w, r)
			}
		}))
		e := new(Watcher).read(t.Context(), config.Engine{Type: "llamacpp", URL: srv.URL})
		srv.Close()
		if e.Up != tc.up || e.MetricsReported || e.Metrics.InFlightReported != tc.idle {
			t.Errorf("%+v: %+v", tc, e)
		}
	}
}

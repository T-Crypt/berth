// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package engines

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
)

func TestParseProm(t *testing.T) {
	v := ParseProm(`# HELP llamacpp:tokens_predicted_total x
# TYPE llamacpp:tokens_predicted_total counter
llamacpp:tokens_predicted_total 120
llamacpp:requests_processing{slot="0"} 1
llamacpp:requests_processing{slot="1",note="a}b"} 2
bad line here
ninfer:draft_accepted_tokens_total 7e1
`)
	if v["llamacpp:tokens_predicted_total"] != 120 || v["llamacpp:requests_processing"] != 3 || v["ninfer:draft_accepted_tokens_total"] != 70 {
		t.Fatalf("parsed %v", v)
	}
}

// llama-swap lists a loaded NInfer and a loading model; only the ready one's
// upstream metrics are summed, and decode tok/s comes from counter deltas.
func TestLlamaSwapFollowsUpstreamsAndComputesRates(t *testing.T) {
	var tokens atomic.Int64
	tokens.Store(1000)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := tokens.Load()
		fmt.Fprintf(w, "llamacpp:tokens_predicted_total %d\nllamacpp:tokens_predicted_seconds_total %g\nllamacpp:requests_processing 1\nninfer:draft_tokens_total 30\n", n, float64(n)/100)
	}))
	defer upstream.Close()
	swap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/running" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"running":[{"model":"NInfer-Qwen3.8-27B","state":"ready","proxy":%q},{"model":"Next","state":"starting","proxy":"http://127.0.0.1:1"}]}`, upstream.URL)
	}))
	defer swap.Close()

	w := &Watcher{Engines: []config.Engine{{Name: "llama-swap", Type: "llama-swap", URL: swap.URL}}}
	w.Poll(context.Background())
	tokens.Store(1500) // 500 tokens in 5 s of decode = 100 t/s
	w.Poll(context.Background())

	got := w.Snapshot()
	if len(got) != 1 || !got[0].Up || len(got[0].Models) != 2 {
		t.Fatalf("snapshot = %+v", got)
	}
	e := got[0]
	if e.Metrics.OutputTokens != 1500 || e.Metrics.Processing != 1 || e.Metrics.DraftTokens != 30 {
		t.Fatalf("metrics = %+v", e.Metrics)
	}
	if e.DecodeTPS < 99.9 || e.DecodeTPS > 100.1 {
		t.Fatalf("decode = %v t/s, want 100", e.DecodeTPS)
	}
	if !e.MetricsReported {
		t.Fatal("metrics_reported = false with a serving upstream")
	}
}

// A router stays up when its child's metrics endpoint misses a read.
// The next total is a new baseline, even if the same model is ready.
func TestLlamaSwapMetricsGap(t *testing.T) {
	var tokens atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			fmt.Fprintf(w, `{"running":[{"model":"orchard","state":"ready","proxy":"http://%s"}]}`, r.Host)
		case "/metrics":
			n := tokens.Load()
			if n < 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, "llamacpp:tokens_predicted_total %d\nllamacpp:tokens_predicted_seconds_total %d\n", n, n/100)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "pool", Type: "llama-swap", URL: srv.URL}}}
	for _, tc := range []struct {
		tokens int64
		rate   float64
	}{
		{1000, 0}, {1500, 100}, {-1, 0}, {1500, 0}, {1600, 100},
	} {
		tokens.Store(tc.tokens)
		w.Poll(t.Context())
		e := w.Snapshot()[0]
		if !e.Up || e.MetricsReported != (tc.tokens >= 0) {
			t.Fatalf("tokens %d: up=%v reported=%v", tc.tokens, e.Up, e.MetricsReported)
		}
		if e.DecodeTPS != tc.rate {
			t.Errorf("tokens %d: decode = %g, want %g", tc.tokens, e.DecodeTPS, tc.rate)
		}
	}
	in := w.Insights(w.Snapshot()[0].At)
	if in == nil || len(in.Leaderboard) != 1 {
		t.Fatal("missing model")
	}
	if n := in.Leaderboard[0].Output; n != 600 {
		t.Errorf("leaderboard output = %g, want 600", n)
	}
}

// llama-swap starts llama-server without --metrics, so the proxy answers 501:
// the engine stays up with its model listed and the counters read unreported,
// never a measured zero.
func TestLlamaSwapWithoutMetrics(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			w.WriteHeader(http.StatusNotImplemented)
			fmt.Fprint(w, "This server does not support metrics endpoint. Start it with --metrics")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	swap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/running" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"running":[{"model":"Qwen3-8B","state":"ready","proxy":%q}]}`, upstream.URL)
	}))
	defer swap.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "llama-swap", Type: "llama-swap", URL: swap.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if !e.Up || len(e.Models) != 1 || e.Models[0].Name != "Qwen3-8B" {
		t.Fatalf("engine = %+v", e)
	}
	if e.Metrics.OutputTokens != 0 || e.MetricsReported {
		t.Fatalf("metrics = %+v reported = %v, want zero counters unreported", e.Metrics, e.MetricsReported)
	}
}

// A router can report counters on every poll even though one child
// missed a read. Its old tokens must not appear as fresh output.
func TestLlamaSwapPartialMetrics(t *testing.T) {
	var step atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := step.Load()
		switch r.URL.Path {
		case "/running":
			a := fmt.Sprintf(`{"model":"a","state":"ready","proxy":"http://%s/a"}`, r.Host)
			b := fmt.Sprintf(`{"model":"b","state":"ready","proxy":"http://%s/b"}`, r.Host)
			if i == 4 {
				a, b = b, a
			}
			fmt.Fprintf(w, `{"running":[%s,%s]}`, a, b)
		case "/a/metrics":
			fmt.Fprint(w, "llamacpp:tokens_predicted_total 100\nllamacpp:tokens_predicted_seconds_total 10\n")
		case "/b/metrics":
			if i == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			n := max(i-2, 0)
			fmt.Fprintf(w, "llamacpp:tokens_predicted_total %d\nllamacpp:tokens_predicted_seconds_total %d\n", 1000+20*n, 20+n)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "pool", Type: "llama-swap", URL: srv.URL}}}
	for i, tc := range []struct{ sum, rate float64 }{
		{1100, 0}, {100, 0}, {1100, 0}, {1120, 20}, {1140, 20},
	} {
		step.Store(int64(i))
		w.Poll(t.Context())
		e := w.Snapshot()[0]
		if !e.Up || !e.MetricsReported || len(e.Models) != 2 || e.Metrics.OutputTokens != tc.sum {
			t.Fatalf("sample %d: %+v", i, e)
		}
		if e.DecodeTPS != tc.rate {
			t.Errorf("sample %d: decode = %g, want %g", i, e.DecodeTPS, tc.rate)
		}
	}
}

// A llama-swap id is whatever the operator named the model, so the file its
// cmd loads is what ties it to the library (#197).
func TestLlamaSwapReportsTheModelFile(t *testing.T) {
	const cmd = `llama-server --port 5800 --model "F:\AI\.lmstudio\models\unsloth\Qwen3.8-27B-GGUF\Qwen3.8-27B-UD-IQ4_XS.gguf" -c 32768`
	swap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/running" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"running":[{"model":"qwen-3.8-27b","state":"ready","cmd":%q},{"model":"no-cmd","state":"ready"}]}`, cmd)
	}))
	defer swap.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "llama-swap", Type: "llama-swap", URL: swap.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if len(e.Models) != 2 {
		t.Fatalf("engine = %+v", e)
	}
	if got, want := e.Models[0].File, `F:\AI\.lmstudio\models\unsloth\Qwen3.8-27B-GGUF\Qwen3.8-27B-UD-IQ4_XS.gguf`; got != want {
		t.Errorf("file = %q, want %q", got, want)
	}
	if e.Models[1].File != "" {
		t.Errorf("a model with no cmd names no file, got %q", e.Models[1].File)
	}
}

func TestOllamaReportsModelsAsEngineClaims(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[{"name":"qwen3:8b","size_vram":6000000000}]}`)
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "ollama", Type: "ollama", URL: srv.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if !e.Up || len(e.Models) != 1 || e.Models[0].ReportedVRAM != 6000000000 {
		t.Fatalf("engine = %+v", e)
	}
}

func TestDownEngineIsReportedNotHidden(t *testing.T) {
	w := &Watcher{Engines: []config.Engine{{Name: "gone", Type: "llamacpp", URL: "http://127.0.0.1:1"}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if e.Up || e.Error == "" {
		t.Fatalf("down engine = %+v", e)
	}
	if e.State != "down" {
		t.Errorf("state = %q, want down (never confirmed up)", e.State)
	}
}

// TestEngineStateLatches: an engine that answers is up; one that was up
// and stops answering is latched - distinct from down, which was never
// confirmed up; answering again clears the latch, and a later failure
// latches it once more.
func TestEngineStateLatches(t *testing.T) {
	var up atomic.Bool
	up.Store(false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, "llamacpp:tokens_predicted_total 10\n")
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{
		{Name: "flip", Type: "llamacpp", URL: srv.URL},
		{Name: "never", Type: "llamacpp", URL: "http://127.0.0.1:1"},
	}}
	poll := func() (string, string, bool) {
		w.Poll(context.Background())
		s := w.Snapshot()
		return s[0].State, s[1].State, s[0].Up
	}
	cases := []struct {
		name   string
		up     bool
		flip   string // flip's state after the poll
		never  string
		flipUp bool
	}{
		{"fresh failure is down; never-up stays down", false, "down", "down", false},
		{"recovery is up", true, "up", "down", true},
		{"failure after up latches", false, "latched", "down", false},
		{"failure keeps it latched", false, "latched", "down", false},
		{"up again clears the latch", true, "up", "down", true},
		{"failure latches again", false, "latched", "down", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up.Store(c.up)
			gotFlip, gotNever, gotUp := poll()
			if gotFlip != c.flip {
				t.Errorf("flip state = %q, want %q", gotFlip, c.flip)
			}
			if gotNever != c.never {
				t.Errorf("never state = %q, want %q", gotNever, c.never)
			}
			if gotUp != c.flipUp {
				t.Errorf("flip up = %v, want %v (Up stays the boolean form)", gotUp, c.flipUp)
			}
		})
	}
}

func TestCustomMap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stats" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, "my_out_total 42\nmy_queue 3\n")
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "mine", Type: "custom", URL: srv.URL, Metrics: "/stats",
		Map: map[string]string{"output_tokens": "my_out_total", "waiting": "my_queue"}}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if e.Metrics.OutputTokens != 42 || e.Metrics.Waiting != 3 {
		t.Fatalf("metrics = %+v", e.Metrics)
	}
	if !e.MetricsReported {
		t.Fatal("metrics_reported = false after a mapped metrics read")
	}
}

// llamacppSlotsFake serves the llama.cpp family's three endpoints: the
// required /metrics, and /props + /slots with one busy and one idle slot.
func llamacppSlotsFake() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprint(w, "llamacpp:prompt_tokens_total 100\nllamacpp:tokens_predicted_total 50\nllamacpp:requests_processing 1\n")
		case "/props":
			fmt.Fprint(w, `{"n_ctx":8192,"default_generation_settings":{}}`)
		case "/slots":
			fmt.Fprint(w, `[
				{"id":0,"state":"processing","n_ctx":8192,"n_prompt_tokens":4000,"n_prompt_tokens_cache":3500},
				{"id":1,"state":"idle","n_ctx":8192,"n_prompt_tokens":0,"n_prompt_tokens_cache":0}]`)
		default:
			http.NotFound(w, r)
		}
	}))
}

// The llama.cpp family reads its context window from /props and its live KV
// pool from /slots, and both sit beside the metrics that decide up/down.
func TestLlamaCppReadsPropsAndSlots(t *testing.T) {
	srv := llamacppSlotsFake()
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "ninfer", Type: "llamacpp", URL: srv.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if !e.Up || e.Error != "" {
		t.Fatalf("engine = %+v", e)
	}
	if !e.MetricsReported {
		t.Fatal("metrics_reported = false after /metrics answered")
	}
	if e.Window != 8192 {
		t.Fatalf("window = %d, want 8192", e.Window)
	}
	if len(e.Slots) != 2 {
		t.Fatalf("slots = %+v, want 2", e.Slots)
	}
	s0, s1 := e.Slots[0], e.Slots[1]
	if s0.ID != "s0" || s0.Window != 8192 || s0.Used != 4000 || s0.Cached != 3500 || !s0.Processing || s0.Model != "" {
		t.Fatalf("slot 0 = %+v", s0)
	}
	if s1.ID != "s1" || s1.Used != 0 || s1.Cached != 0 || s1.Processing || s1.Model != "" {
		t.Fatalf("slot 1 = %+v", s1)
	}
}

// A build without /props and /slots (404 on both) stays up: zero window, no
// slots, no error - the pool panel simply has nothing for this engine.
func TestLlamaCppDegradesWithoutPropsAndSlots(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			fmt.Fprint(w, "llamacpp:tokens_predicted_total 10\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "kobold", Type: "llamacpp", URL: srv.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if !e.Up || e.Error != "" {
		t.Fatalf("engine = %+v", e)
	}
	if e.Window != 0 || len(e.Slots) != 0 {
		t.Fatalf("window = %d slots = %+v, want 0 and none", e.Window, e.Slots)
	}
}

// NInfer shares the llama.cpp reader: the same /props and /slots fetches.
func TestNInferReadsSlots(t *testing.T) {
	srv := llamacppSlotsFake()
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "ninfer", Type: "ninfer", URL: srv.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if !e.Up || e.Window != 8192 || len(e.Slots) != 2 {
		t.Fatalf("engine = %+v", e)
	}
	if e.Slots[0].ID != "s0" || e.Slots[0].Used != 4000 || !e.Slots[0].Processing {
		t.Fatalf("slot 0 = %+v", e.Slots[0])
	}
}

// NInfer's live build reports is_processing, not llama.cpp's state, and 404s
// on /props: a generating slot must still read as processing, and the zero
// window must not read as an error.
func TestNInferSlotsUseIsProcessing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprint(w, "llamacpp:prompt_tokens_total 100\nllamacpp:tokens_predicted_total 50\nllamacpp:requests_processing 1\n")
		case "/slots":
			fmt.Fprint(w, `[
				{"id":0,"is_processing":true,"n_ctx":262144,"n_prompt_tokens":111166,"n_prompt_tokens_cache":111166},
				{"id":1,"is_processing":false,"n_ctx":262144,"n_prompt_tokens":0,"n_prompt_tokens_cache":0}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "ninfer", Type: "ninfer", URL: srv.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if !e.Up || e.Error != "" {
		t.Fatalf("engine = %+v", e)
	}
	if e.Window != 0 {
		t.Fatalf("window = %d, want 0: this build 404s on /props", e.Window)
	}
	if len(e.Slots) != 2 {
		t.Fatalf("slots = %+v, want 2", e.Slots)
	}
	s0, s1 := e.Slots[0], e.Slots[1]
	if s0.ID != "s0" || s0.Window != 262144 || s0.Used != 111166 || s0.Cached != 111166 || !s0.Processing {
		t.Fatalf("slot 0 = %+v, want the generating slot processing", s0)
	}
	if s1.ID != "s1" || s1.Processing {
		t.Fatalf("slot 1 = %+v, want idle", s1)
	}
}

// A down engine's best-effort fetches are skipped: a server that serves
// /slots and /props but not the /metrics that decides up/down stays down
// and carries no window and no slots.
func TestDownEngineFetchesNoSlots(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			fmt.Fprint(w, `{"n_ctx":8192}`)
		case "/slots":
			fmt.Fprint(w, `[{"id":0,"state":"processing","n_ctx":8192,"n_prompt_tokens":4000,"n_prompt_tokens_cache":0}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "ninfer", Type: "ninfer", URL: srv.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if e.Up || e.Error == "" {
		t.Fatalf("engine = %+v, want down: /metrics 404 decides up/down", e)
	}
	if e.Window != 0 || len(e.Slots) != 0 {
		t.Fatalf("down engine = window %d slots %+v, want 0 and none", e.Window, e.Slots)
	}
}

// llama-swap takes each ready model's window from its proxy's /props and the
// model's slots from the proxy's /slots, tagged with the model's name; a
// starting model contributes neither. The engine's window is the max.
func TestLlamaSwapModelWindowAndSlots(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprint(w, "llamacpp:tokens_predicted_total 100\nllamacpp:tokens_predicted_seconds_total 1\n")
		case "/props":
			fmt.Fprint(w, `{"n_ctx":4096}`)
		case "/slots":
			fmt.Fprint(w, `[{"id":0,"state":"processing","n_ctx":4096,"n_prompt_tokens":1000,"n_prompt_tokens_cache":500}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	swap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/running" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"running":[{"model":"NInfer-Qwen3.8-27B","state":"ready","proxy":%q},{"model":"Next","state":"starting","proxy":"http://127.0.0.1:1"}]}`, upstream.URL)
	}))
	defer swap.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "llama-swap", Type: "llama-swap", URL: swap.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if !e.Up || len(e.Models) != 2 {
		t.Fatalf("engine = %+v", e)
	}
	if e.Models[0].Name != "NInfer-Qwen3.8-27B" || e.Models[0].Window != 4096 {
		t.Fatalf("ready model = %+v, want window 4096", e.Models[0])
	}
	if e.Models[1].Window != 0 {
		t.Fatalf("starting model = %+v, must carry no window", e.Models[1])
	}
	if e.Window != 4096 {
		t.Fatalf("engine window = %d, want the max ready model's 4096", e.Window)
	}
	if len(e.Slots) != 1 {
		t.Fatalf("slots = %+v, want the one slot of the ready model", e.Slots)
	}
	s := e.Slots[0]
	if s.ID != "s0" || s.Model != "NInfer-Qwen3.8-27B" || s.Window != 4096 || s.Used != 1000 || s.Cached != 500 || !s.Processing {
		t.Fatalf("slot = %+v", s)
	}
}

// strata's /health is open on every install; /metrics totals counters since
// the server started, and the rates come from the deltas between polls.
func TestStrataReadsHealthAndMetrics(t *testing.T) {
	var prompt, output, promptMS, decodeMS atomic.Int64
	prompt.Store(1000)
	output.Store(1000)
	promptMS.Store(2000)
	decodeMS.Store(50000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			fmt.Fprint(w, `{"status":"ok","max_context":32768,"model":"strata-iq2_xs","images":true,"api_key":false,"loaded":true,"service":"strata"}`)
		case "/metrics":
			fmt.Fprintf(w, `{"engine":{"model":"strata-iq2_xs"},"live":{"state":"generating","queued":2},"totals":{"since":1,"requests":9,"prompt_tokens":%d,"reused":1,"output_tokens":%d,"prompt_ms":%d,"decode_ms":%d}}`, prompt.Load(), output.Load(), promptMS.Load(), decodeMS.Load())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "strata", Type: "strata", URL: srv.URL}}}
	w.Poll(context.Background())
	prompt.Add(1000) // 1000 prompt tokens in 2 s = 500 t/s
	output.Add(500)  // 500 tokens in 25 s of decode = 20 t/s
	promptMS.Add(2000)
	decodeMS.Add(25000)
	w.Poll(context.Background())

	got := w.Snapshot()
	if len(got) != 1 || !got[0].Up {
		t.Fatalf("snapshot = %+v", got)
	}
	e := got[0]
	if len(e.Models) != 1 || e.Models[0].Name != "strata-iq2_xs" || e.Models[0].State != "loaded" {
		t.Fatalf("models = %+v", e.Models)
	}
	if e.Metrics.OutputTokens != 1500 || e.Metrics.Processing != 1 || e.Metrics.Waiting != 2 {
		t.Fatalf("metrics = %+v", e.Metrics)
	}
	if !e.MetricsReported {
		t.Fatal("metrics_reported = false with serving /metrics")
	}
	if e.DecodeTPS < 19.9 || e.DecodeTPS > 20.1 {
		t.Fatalf("decode = %v t/s, want 20", e.DecodeTPS)
	}
	if e.PrefillTPS < 499.9 || e.PrefillTPS > 500.1 {
		t.Fatalf("prefill = %v t/s, want 500", e.PrefillTPS)
	}
	// the window comes from /health's max_context, on the model and on the engine
	if e.Window != 32768 || e.Models[0].Window != 32768 {
		t.Fatalf("windows: engine %d model %d, want 32768", e.Window, e.Models[0].Window)
	}
}

// a keyed strata install refuses /metrics; /health still reports the model
// and its window, so the engine stays up with zero counters.
func TestStrataKeyedInstallStaysUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			fmt.Fprint(w, `{"status":"ok","max_context":16384,"model":"m1","loaded":true,"service":"strata"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "strata", Type: "strata", URL: srv.URL}}}
	w.Poll(context.Background())
	e := w.Snapshot()[0]
	if !e.Up || e.Error != "" {
		t.Fatalf("engine = %+v", e)
	}
	if len(e.Models) != 1 || e.Models[0].Name != "m1" || e.Models[0].State != "loaded" || e.Metrics.OutputTokens != 0 {
		t.Fatalf("engine = %+v", e)
	}
	// the window still parses from /health alone while /metrics is a 401
	if e.Window != 16384 || e.Models[0].Window != 16384 {
		t.Fatalf("windows: engine %d model %d, want 16384", e.Window, e.Models[0].Window)
	}
	if e.MetricsReported {
		t.Fatal("metrics_reported = true while /metrics is refused")
	}
}

// TestHeldRateDuringGeneration replays issue 147: llama.cpp adds a
// request's tokens to its counters only when the request ends, so reads
// inside a generation see frozen counters while requests_processing is 1.
// The engine shows the rate the counters last measured while it works, 0
// while idle, and forgets the rate when the counters go back (a restart).
func TestHeldRateDuringGeneration(t *testing.T) {
	var mu sync.Mutex
	tokens, seconds, processing := 1000.0, 100.0, 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, "llamacpp:tokens_predicted_total %g\nllamacpp:tokens_predicted_seconds_total %g\nllamacpp:requests_processing %d\n", tokens, seconds, processing)
	}))
	defer srv.Close()
	set := func(tok, sec float64, proc int) {
		mu.Lock()
		tokens, seconds, processing = tok, sec, proc
		mu.Unlock()
	}
	w := &Watcher{Engines: []config.Engine{{Name: "llama", Type: "llamacpp", URL: srv.URL}}}
	decode := func() float64 {
		w.Poll(context.Background())
		return w.Snapshot()[0].DecodeTPS
	}
	for i, step := range []struct {
		tok, sec float64
		proc     int
		want     float64
	}{
		{1000, 100, 1, 0},    // first read: nothing measured yet
		{1000, 100, 1, 0},    // generating, no rate measured before
		{1525, 150, 1, 10.5}, // the request ended: 525 tokens in 50 s
		{1525, 150, 1, 10.5}, // the next request, counters frozen
		{1525, 150, 1, 10.5}, // still frozen, still generating
		{1525, 150, 0, 0},    // idle
		{1525, 150, 1, 10.5}, // a new request after idle shows the last rate
		{10, 1, 1, 0},        // a restart: the counters went back
		{10, 1, 1, 0},        // and the old rate is gone
	} {
		set(step.tok, step.sec, step.proc)
		if got := decode(); got != step.want {
			t.Fatalf("step %d: decode = %v t/s, want %v", i, got, step.want)
		}
	}
}

// A complete slot list can establish idle without a request gauge. A
// partial reading can show work, but it cannot establish idle on its own.
func TestSlotReadingsDetermineActivity(t *testing.T) {
	for _, tc := range []struct {
		name, kind, slots, metrics string
		busy, known                bool
	}{
		{"custom-idle", "custom", `[{"state":"idle"}]`, "", false, true},
		{"strata-idle", "strata", `[{"is_processing":false}]`, "", false, true},
		{"strata-totals", "strata", `[{"is_processing":false}]`, `{"totals":{"output_tokens":12}}`, false, true},
		{"no-list", "llamacpp", `null`, "", false, false},
		{"no-state", "ninfer", `[{"id":0,"n_ctx":4096}]`, "", false, false},
		{"incomplete", "llamacpp", `[{"state":"idle"},{"id":1}]`, "", false, false},
		{"partial-busy", "llamacpp", `[{"is_processing":true},{"id":1}]`, "", true, true},
		{"empty", "llamacpp", `[]`, "", false, true},
		{"gauge", "llamacpp", `[{"id":0}]`, "llamacpp:requests_processing 0\n", false, true},
		{"queued", "strata", `[{"state":"idle"}]`, `{"live":{"queued":1}}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					fmt.Fprint(w, `{"loaded":true,"model":"chat"}`)
				case "/slots":
					fmt.Fprint(w, tc.slots)
				case "/metrics":
					if tc.kind == "strata" && tc.metrics == "" {
						http.NotFound(w, r)
						return
					}
					fmt.Fprint(w, tc.metrics)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			e := config.Engine{Name: "local", Type: tc.kind, URL: srv.URL}
			if tc.kind == "custom" {
				e.Slots = "/slots"
			}
			w := &Watcher{Engines: []config.Engine{e}}
			w.Poll(t.Context())
			if !w.Snapshot()[0].Up {
				t.Fatal("slot telemetry changed liveness")
			}
			if b, k := w.Busy("local"); b != tc.busy || k != tc.known {
				t.Errorf("activity = %t,%t want %t,%t", b, k, tc.busy, tc.known)
			}
		})
	}
}

// A ready model's proxy can serve the same metrics Berth reads from
// vLLM or SGLang directly. A zero gauge reports idle. A missing
// gauge leaves activity unknown.
func TestLlamaSwapReadsBackendMetrics(t *testing.T) {
	for _, tc := range []struct {
		name, family, gauges string
		running, waiting     float64
		known                bool
	}{
		{"running", "vllm", "vllm:num_requests_running{model_name=\"chat\"} 2\n", 2, 0, true},
		{"queued", "sglang", "sglang:num_requests_waiting 1\n", 0, 1, true},
		{"idle", "vllm", "vllm:num_requests_running 0\n", 0, 0, true},
		{"unknown", "sglang", "", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/metrics" {
					http.NotFound(w, r)
					return
				}
				reads.Add(1)
				fmt.Fprintf(w, "%s:prompt_tokens_total 120\n%s:generation_tokens_total 12\n%s", tc.family, tc.family, tc.gauges)
			}))
			defer child.Close()
			swap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/running" {
					http.NotFound(w, r)
					return
				}
				fmt.Fprintf(w, `{"running":[{"model":"chat","state":"ready","proxy":%q}]}`, child.URL)
			}))
			defer swap.Close()
			watcher := &Watcher{Engines: []config.Engine{{Name: "swap", Type: "llama-swap", URL: swap.URL}}}
			watcher.Poll(t.Context())
			e := watcher.Snapshot()[0]
			m := e.Metrics
			if !e.Up || !e.MetricsReported || reads.Load() != 1 {
				t.Fatalf("up=%t reported=%t reads=%d", e.Up, e.MetricsReported, reads.Load())
			}
			if m.PromptTokens != 120 || m.OutputTokens != 12 || m.Processing != tc.running || m.Waiting != tc.waiting {
				t.Errorf("upstream metrics = %+v", m)
			}
			if busy, known := watcher.Busy("chat"); known != tc.known || busy != (tc.running+tc.waiting > 0) {
				t.Errorf("busy=%t known=%t", busy, known)
			}
		})
	}
}

// A router can add tokens from several models. Dividing their sum by
// just the llama.cpp model's busy seconds would inflate the rate.
func TestLlamaSwapMixedRates(t *testing.T) {
	var step atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			fmt.Fprintf(w, `{"running":[
				{"model":"a","state":"ready","proxy":"http://%s/a"},
				{"model":"b","state":"ready","proxy":"http://%s/b"}
			]}`, r.Host, r.Host)
		case "/a/metrics":
			n := step.Load() + 1
			fmt.Fprintf(w, "llamacpp:tokens_predicted_total %d\nllamacpp:tokens_predicted_seconds_total %g\n", 10*n, float64(n)/8)
		case "/b/metrics":
			fmt.Fprintf(w, "vllm:generation_tokens_total %d\n", 30*step.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	w := &Watcher{Engines: []config.Engine{{Name: "swap", Type: "llama-swap", URL: s.URL}}}
	w.Poll(t.Context())
	prev := w.Snapshot()[0]
	step.Store(1)
	w.Poll(t.Context())
	cur := w.Snapshot()[0]
	cur.At = prev.At.Add(2 * time.Second)
	rates(&cur, prev)
	if cur.Metrics.OutputTokens != 50 || cur.DecodeTPS != 20 {
		t.Fatalf("output tokens = %g, rate = %g, want 50 and 20", cur.Metrics.OutputTokens, cur.DecodeTPS)
	}
}

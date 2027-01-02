// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

// A render asked for while a game holds the card is queued, answered at
// once with a berth id, kept across a gateway restart, submitted when the
// game lets go, and read back from /history under the berth id.
func TestComfyJobQueuedWhileTheCardIsHeldRunsWhenItIsFree(t *testing.T) {
	sock, b := daemon(t)
	game, err := b.Acquire(context.Background(), broker.Request{Engine: "game", Priority: broker.Hold, Pinned: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	comfy := freeAddr(t)
	queue := filepath.Join(t.TempDir(), "comfyui-queue.json")
	gateway := func() *Gateway {
		return &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			DeferredFile: queue,
			Engines: []config.Engine{{Name: "comfyui", Type: "comfyui", URL: "http://" + comfy,
				Start: []string{"env", "BERTH_GW_COMFY=" + comfy, os.Args[0]}, OnBusy: "queue"}}}
	}
	first := httptest.NewServer(gateway().Handler())

	resp := call(t, "POST", first.URL+"/prompt", `{"prompt":{"3":{"class_type":"KSampler"}}}`)
	var got struct {
		PromptID string `json:"prompt_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	why := resp.Header.Get("X-Berth-Deferred")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(got.PromptID, "berth-") || !strings.Contains(why, "holds the card") {
		t.Fatalf("prompt = %d %+v, X-Berth-Deferred %q", resp.StatusCode, got, why)
	}
	for _, l := range b.Status().Leases {
		if l.Engine == "comfyui" {
			t.Fatalf("ComfyUI started while the game held the card: %+v", b.Status().Leases)
		}
	}
	history := func(srv *httptest.Server) string {
		resp := call(t, "GET", srv.URL+"/history/"+got.PromptID, "")
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return string(body)
	}
	if h := history(first); strings.TrimSpace(h) != "{}" {
		t.Fatalf("history while queued = %s, want {}", h)
	}
	first.Close()

	// The gateway restarts; the job is on disk and the new one picks it up.
	g := gateway()
	second := httptest.NewServer(g.Handler())
	defer second.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.Background(ctx, 50*time.Millisecond)

	game.Release()
	until(t, "the queued render to come back from ComfyUI under its berth id", func() bool {
		h := history(second)
		return strings.Contains(h, `"`+got.PromptID+`"`) && strings.Contains(h, "history-marker")
	})
}

// A refused job stays queued even when enough later jobs have been
// submitted to fill the history. A restart must find it and a successful
// retry must still have a history entry.
func TestComfyHistoryKeepsPendingJobs(t *testing.T) {
	var posts atomic.Int32
	comfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/queue":
			fmt.Fprint(w, `{"queue_running":[],"queue_pending":[]}`)
		case "/prompt":
			n := posts.Add(1)
			if n == 1 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, `{"prompt_id":"job-%d"}`, n)
		default:
			http.NotFound(w, r)
		}
	}))
	defer comfy.Close()
	dir := t.TempDir()
	sock := statusDaemon(t, proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}}})
	gateway := func() *Gateway {
		return &Gateway{Socket: sock, Log: slogDiscard(),
			DeferredFile: filepath.Join(dir, "queue.json"),
			Engines:      []config.Engine{{Name: "paint", Type: "comfyui", URL: comfy.URL, OnBusy: "queue"}}}
	}
	g := gateway()
	pending := func(id string) deferredJob {
		return deferredJob{ID: id, Engine: "paint", Body: json.RawMessage(`{"prompt":{}}`)}
	}
	jobs := []deferredJob{pending("berth-first")}
	for i := range keepSubmitted - 1 {
		jobs = append(jobs, deferredJob{ID: fmt.Sprintf("berth-%d", i), Engine: "paint", Prompt: "done"})
	}
	g.deferred = &deferredBook{Jobs: append(jobs, pending("berth-last"))}
	g.submitDeferred(t.Context())

	again := gateway()
	saved := again.book().Jobs
	if len(saved) != keepSubmitted+1 || saved[0].ID != "berth-first" || saved[0].Prompt != "" {
		t.Fatalf("lost the refused job, %d entries after restart", len(saved))
	}
	again.submitDeferred(t.Context())
	saved = gateway().book().Jobs
	if len(saved) != keepSubmitted || posts.Load() != 3 {
		t.Fatalf("after retry: %d history entries, %d posts", len(saved), posts.Load())
	}
	if last := saved[len(saved)-1]; last.ID != "berth-first" || last.Prompt != "job-3" {
		t.Fatalf("the retry's history is missing: %+v", last)
	}
}

// A client retries after a queue error. The failed attempt must leave
// neither a receipt nor a second workflow waiting in memory.
func TestComfyQueueNeedsASavedJob(t *testing.T) {
	for _, failure := range []string{"read", "decode", "write"} {
		t.Run(failure, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "queue.json")
			g := &Gateway{DeferredFile: file, Log: slogDiscard()}
			write := func(data string) {
				t.Helper()
				if err := os.WriteFile(file, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			const saved = `{"jobs":[{"id":"berth-old","engine":"paint","body":{}}]}`
			const broken = `{"jobs":[{"id":"berth-old"`
			if failure == "write" {
				write(saved)
				g.mu.Lock()
				g.book()
				g.mu.Unlock()
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
			if failure == "decode" {
				write(broken)
			} else if err := os.Mkdir(file, 0700); err != nil {
				t.Fatal(err)
			}
			queue := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r := httptest.NewRequest("POST", "/prompt", strings.NewReader(`{"prompt":{}}`))
				g.deferPrompt(w, r, &config.Engine{Name: "paint"}, "held")
				return w
			}
			w := queue()
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("X-Berth-Deferred") != "" || strings.Contains(w.Body.String(), "prompt_id") {
				t.Fatalf("failed queue returned %d %s", w.Code, w.Body.String())
			}
			if failure == "decode" {
				if data, err := os.ReadFile(file); err != nil || string(data) != broken {
					t.Fatalf("unreadable queue overwritten: %s, %v", data, err)
				}
			} else if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			write(saved)
			w = queue()
			if w.Code != http.StatusOK || w.Header().Get("X-Berth-Deferred") == "" {
				t.Fatalf("retry returned %d %s", w.Code, w.Body.String())
			}
			var book deferredBook
			data, err := os.ReadFile(file)
			if err != nil || json.Unmarshal(data, &book) != nil || len(book.Jobs) != 2 || book.Jobs[0].ID != "berth-old" ||
				!strings.Contains(w.Body.String(), book.Jobs[1].ID) {
				t.Fatalf("want the old job and just the retry, got %s (%v)", data, err)
			}
		})
	}
}

// The UI uses alpha, even when beta comes first in the configuration.
// Check whose hold matters and who receives the job after a restart.
func TestComfyWorkflowStaysWithItsEngine(t *testing.T) {
	for _, state := range []string{"other-held", "own-held", "reordered", "missing"} {
		t.Run(state, func(t *testing.T) {
			var a, b atomic.Int32
			worker := func(name, card string, posts *atomic.Int32) config.Engine {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/queue":
						fmt.Fprint(w, `{"queue_running":[],"queue_pending":[]}`)
					case "/prompt":
						posts.Add(1)
						fmt.Fprintf(w, `{"prompt_id":%q}`, name)
					case "/history/" + name:
						fmt.Fprintf(w, `{%q:{"ran":%q}}`, name, name)
					default:
						fmt.Fprint(w, "{}")
					}
				}))
				t.Cleanup(srv.Close)
				return config.Engine{Type: "comfyui", Name: name, GPU: card, URL: srv.URL, OnBusy: "queue"}
			}
			alpha, beta := worker("alpha", "gpu0", &a), worker("beta", "gpu1", &b)
			st := proto.Status{
				GPUs:    []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Scheduled: true}},
				Engines: []proto.Engine{{Name: "alpha", Type: "comfyui", URL: alpha.URL, Up: true}},
			}
			order := []config.Engine{beta, alpha}
			if state == "reordered" || state == "missing" {
				order = []config.Engine{alpha, beta}
			}
			card := "gpu0"
			if state == "other-held" {
				card = "gpu1"
			}
			st.Leases = []proto.Lease{{Engine: "game", Card: card, State: "active", Pinned: true}}
			file := filepath.Join(t.TempDir(), "queue.json")
			gateway := func(entries ...config.Engine) *Gateway {
				return &Gateway{Socket: statusDaemon(t, st), Key: testKey, Log: slogDiscard(), DeferredFile: file, Engines: entries}
			}
			first := httptest.NewServer(gateway(order...).Handler())
			resp := call(t, "POST", first.URL+"/prompt", `{"prompt":{}}`)
			body := readAll(resp)
			first.Close()
			var got struct {
				ID string `json:"prompt_id"`
			}
			if resp.StatusCode != 200 || json.Unmarshal([]byte(body), &got) != nil {
				t.Fatalf("prompt = %d %s", resp.StatusCode, body)
			}
			if state == "other-held" {
				if got.ID != "alpha" || a.Load() != 1 || b.Load() != 0 {
					t.Fatalf("a hold on beta deferred alpha's prompt: %s", body)
				}
				return
			}
			if !strings.HasPrefix(got.ID, "berth-") || a.Load()+b.Load() != 0 {
				t.Fatalf("prompt ran during alpha's hold: %s", body)
			}
			st.Leases = nil
			if state == "missing" {
				gateway(beta).submitDeferred(t.Context())
				if b.Load() != 0 {
					t.Fatal("beta took a missing engine's job")
				}
			}
			gateway(beta, alpha).submitDeferred(t.Context())
			last := httptest.NewServer(gateway(beta, alpha).Handler())
			defer last.Close()
			h := readAll(call(t, "GET", last.URL+"/history/"+got.ID, ""))
			if a.Load() != 1 || b.Load() != 0 || !strings.Contains(h, got.ID) || !strings.Contains(h, `"ran":"alpha"`) {
				t.Fatalf("posts to alpha and beta = %d and %d, history %s", a.Load(), b.Load(), h)
			}
		})
	}
}

// The first prompt succeeds, but its id cannot be saved. Save that
// receipt when storage recovers before sending any more work.
func TestComfyRetriesSavingPromptIDs(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d", n), func(t *testing.T) {
			var posts atomic.Int32
			worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/queue" {
					fmt.Fprint(w, "{}")
					return
				}
				fmt.Fprintf(w, `{"prompt_id":"result-%d"}`, posts.Add(1))
			}))
			defer worker.Close()
			file := filepath.Join(t.TempDir(), "queue.json")
			sock := statusDaemon(t, proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}}})
			gateway := func() *Gateway {
				return &Gateway{Socket: sock, DeferredFile: file, Log: slogDiscard(),
					Engines: []config.Engine{{Name: "paint", Type: "comfyui", OnBusy: "queue", URL: worker.URL}}}
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			g := gateway()
			for range n {
				w := httptest.NewRecorder()
				r := httptest.NewRequest("POST", "/prompt", strings.NewReader(`{"prompt":{}}`))
				g.deferPrompt(w, r, &g.Engines[0], "held")
				if w.Code != http.StatusOK {
					t.Fatal(w.Body.String())
				}
			}
			must(os.Rename(file, file+".old"))
			must(os.Mkdir(file, 0700))
			g.submitDeferred(t.Context())
			g.submitDeferred(t.Context())
			if posts.Load() != 1 {
				t.Errorf("sent %d workflows while the first receipt was unsaved", posts.Load())
			}
			must(os.Remove(file))
			must(os.Rename(file+".old", file))
			g.submitDeferred(t.Context())
			fresh := gateway()
			if fresh.submitDeferred(t.Context()) || int(posts.Load()) != n {
				t.Fatalf("replayed a completed job after restart, got %d posts", posts.Load())
			}
			fresh.mu.Lock()
			defer fresh.mu.Unlock()
			jobs := fresh.book().Jobs
			if len(jobs) != n {
				t.Fatalf("saved %d jobs, want %d", len(jobs), n)
			}
			for i, j := range jobs {
				if j.Prompt != fmt.Sprintf("result-%d", i+1) {
					t.Fatalf("saved prompt %d = %q", i, j.Prompt)
				}
			}
		})
	}
}

// A foreground request can start ComfyUI after a hold ends but before
// the next background tick. Its own live lease can take the waiting job,
// unless someone else is waiting or the lease changes during the probe.
func TestComfyRunningOwnerTakesQueuedJob(t *testing.T) {
	active := &proto.Status{
		GPUs:   []proto.GPU{{Card: "gpu0", Scheduled: true}},
		Leases: []proto.Lease{{Card: "gpu0", ID: "paint-1", Engine: "paint", State: "active"}},
	}
	waiting := *active
	waiting.Waiting = []proto.Lease{{Card: "gpu0", ID: "next", Engine: "game"}}
	var st atomic.Pointer[proto.Status]
	var switchDuringProbe atomic.Bool
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/queue" {
			if switchDuringProbe.Load() {
				st.Store(&waiting)
			}
			fmt.Fprint(w, `{"queue_running":[],"queue_pending":[]}`)
			return
		}
		posts.Add(1)
		fmt.Fprint(w, `{"prompt_id":"saved"}`)
	}))
	defer srv.Close()
	g := &Gateway{Socket: liveStatusDaemon(t, &st), Log: slogDiscard(),
		Engines:  []config.Engine{{Name: "paint", Type: "comfyui", OnBusy: "queue", URL: srv.URL}},
		deferred: &deferredBook{Jobs: []deferredJob{{ID: "berth-1", Engine: "paint", Body: json.RawMessage(`{}`)}}},
	}
	st.Store(&waiting)
	g.submitDeferred(t.Context())
	st.Store(active)
	switchDuringProbe.Store(true)
	g.submitDeferred(t.Context())
	if posts.Load() != 0 {
		t.Fatal("queued job ran ahead of a waiter")
	}
	switchDuringProbe.Store(false)
	st.Store(active)
	g.submitDeferred(t.Context())
	g.submitDeferred(t.Context())
	if posts.Load() != 1 || g.deferred.Jobs[0].Prompt != "saved" {
		t.Fatalf("active owner received %d workflows, want one saved prompt", posts.Load())
	}
}

// A new hold can arrive while ComfyUI answers its probe or a previous
// workflow. Never send the next prompt through that hold.
func TestComfyQueuePausesForNewHold(t *testing.T) {
	for _, phase := range []string{"probe", "accepted", "refused"} {
		t.Run(phase, func(t *testing.T) {
			free := &proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}}}
			held := *free
			held.Leases = []proto.Lease{{ID: "game", Engine: "game", State: "active", Card: "gpu0", Pinned: true}}
			var st atomic.Pointer[proto.Status]
			st.Store(free)
			var paused atomic.Bool
			var early, posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/queue" {
					if phase == "probe" && paused.CompareAndSwap(false, true) {
						st.Store(&held)
					}
					fmt.Fprint(w, "{}")
					return
				}
				if st.Load() == &held {
					early.Add(1)
				}
				n := posts.Add(1)
				if phase != "probe" && paused.CompareAndSwap(false, true) {
					st.Store(&held)
					if phase == "refused" {
						http.Error(w, "retry", http.StatusServiceUnavailable)
						return
					}
				}
				fmt.Fprintf(w, `{"prompt_id":"job-%d"}`, n)
			}))
			defer srv.Close()
			g := &Gateway{Socket: liveStatusDaemon(t, &st), Log: slogDiscard(),
				Engines: []config.Engine{{Name: "paint", Type: "comfyui", URL: srv.URL, OnBusy: "queue"}},
				deferred: &deferredBook{Jobs: []deferredJob{
					{ID: "berth-1", Engine: "paint", Body: json.RawMessage(`{}`)},
					{ID: "berth-2", Engine: "paint", Body: json.RawMessage(`{}`)},
				}},
			}
			g.submitDeferred(t.Context())
			if !paused.Load() || early.Load() != 0 {
				t.Fatalf("hold began = %t, prompts during hold = %d", paused.Load(), early.Load())
			}
			st.Store(free)
			g.submitDeferred(t.Context())
			want := int32(2)
			if phase == "refused" {
				want++
			}
			if posts.Load() != want || g.submitDeferred(t.Context()) {
				t.Fatalf("received %d prompts, want %d and an empty queue", posts.Load(), want)
			}
		})
	}
}

// Two requests can finish reading their bodies in the same clock tick.
func TestComfyPromptsAtTheSameInstantHaveDistinctIDs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &Gateway{Log: slogDiscard()}
		var first string
		for _, body := range []string{`{"prompt":{"n":1}}`, `{"prompt":{"n":2}}`} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", "/prompt", strings.NewReader(body))
			g.deferPrompt(w, r, &config.Engine{Name: "paint"}, "held")
			var reply struct {
				ID string `json:"prompt_id"`
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil || !strings.HasPrefix(reply.ID, deferredPrefix) {
				t.Fatalf("queuing %s: %d %s", body, w.Code, w.Body)
			}
			if reply.ID == first {
				t.Fatalf("both workflows got prompt id %q", first)
			}
			first = reply.ID
		}
	})
}

// A slow probe on gpu0 can take the entire ready timeout on every pass.
// Jobs on gpu1 must still reach their engine in the same pass.
func TestComfyTimeoutLeavesOtherCardsFree(t *testing.T) {
	var probed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/alpha/queue":
			probed.Store(true)
			<-r.Context().Done()
		case "/beta/queue":
			fmt.Fprint(w, "{}")
		case "/beta/prompt":
			fmt.Fprint(w, `{"prompt_id":"done"}`)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	sock := statusDaemon(t, proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Scheduled: true}}})
	g := &Gateway{Socket: sock, Log: slogDiscard(), Ready: 250 * time.Millisecond,
		Engines: []config.Engine{
			{Name: "alpha", Type: "comfyui", GPU: "gpu0", URL: srv.URL + "/alpha", OnBusy: "queue"},
			{Name: "beta", Type: "comfyui", GPU: "gpu1", URL: srv.URL + "/beta", OnBusy: "queue"},
		},
		deferred: &deferredBook{Jobs: []deferredJob{
			{ID: "berth-1", Engine: "alpha", Body: json.RawMessage(`{}`)},
			{ID: "berth-2", Engine: "beta", Body: json.RawMessage(`{}`)},
		}},
	}
	g.submitDeferred(t.Context())
	jobs := g.deferred.Jobs
	if !probed.Load() || jobs[0].Prompt != "" || jobs[1].Prompt != "done" {
		t.Fatalf("timed out alpha and healthy beta got prompt ids %q and %q", jobs[0].Prompt, jobs[1].Prompt)
	}
}

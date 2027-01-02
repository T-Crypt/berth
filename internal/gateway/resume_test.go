// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

// The gateway's resume: a parked engine's lease is queued and woken, and
// nothing is proxied before the wake answers, even though the engine's
// model list answers the whole time.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/park"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runner"
	"github.com/T-Crypt/berth/internal/server"
)

// wakeCard fakes the card the broker reads.
type wakeCard struct {
	mu    sync.Mutex
	total uint64
	procs []gpu.Proc
}

func (c *wakeCard) set(ps ...gpu.Proc) {
	c.mu.Lock()
	c.procs = ps
	c.mu.Unlock()
}

func (c *wakeCard) Read(context.Context) (gpu.Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var used uint64
	for _, p := range c.procs {
		used += p.Used
	}
	return gpu.Snapshot{Total: c.total, Used: used, Free: c.total - used,
		Procs: append([]gpu.Proc(nil), c.procs...), At: time.Now()}, nil
}

// parkDaemon is a berthd with RAM readings the test holds.
func parkDaemon(t *testing.T, card *wakeCard, avail uint64) (string, *broker.Broker) {
	t.Helper()
	return parkDaemonWithTree(t, card, avail, procs.System{})
}

func parkDaemonWithTree(t *testing.T, card *wakeCard, avail uint64, tree procs.Tree) (string, *broker.Broker) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "berth.sock")
	log := slogDiscard()
	b := broker.New(broker.Config{Poll: 20 * time.Millisecond, DefaultWait: 5 * time.Second,
		JuggleWindow: -1, ParkFloor: 1 << 30, ParkResidualMax: 2 << 30,
		MemAvailable: func() uint64 { return avail },
		// The host's own pressure evicts a park, so a busy machine would fail these tests.
		MemPressure: func() float64 { return 0 }, Log: log,
		OOMScoreAdj: func(int, int) (int, error) { return 0, nil },
	}, card, tree)
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go b.Run(ctx)
	go server.Serve(ctx, ln, node.One(b), server.Extras{}, log)
	return sock, b
}

// wakeStub is the parked-capable engine: the sleep-mode endpoints, the
// model list that answers while parked, and every hit in order, so the
// test proves the wake ran before the proxy.
type wakeStub struct {
	sleeps    atomic.Int64
	wakes     atomic.Int64
	wakeDelay time.Duration

	mu    sync.Mutex
	order []string
}

func (s *wakeStub) hit(what string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, what)
	return len(s.order)
}

func (s *wakeStub) nth(what string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, w := range s.order {
		if w == what {
			return i + 1
		}
	}
	return 0
}

func (s *wakeStub) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/sleep", func(w http.ResponseWriter, r *http.Request) {
		s.sleeps.Add(1)
		s.hit("sleep")
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("/wake_up", func(w http.ResponseWriter, r *http.Request) {
		s.hit("wake")
		time.Sleep(s.wakeDelay)
		s.wakes.Add(1)
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		s.hit("models")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"vllm-model"}]}`)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		s.hit("generate")
		w.Header().Set("Content-Type", "text/event-stream")
		for _, tok := range []string{"back", "on the", "card"} {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", tok)
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	return mux
}

// A parked engine is resumed, not started: the lease is queued at its own
// priority, the keep-alive carries the wait, the wake runs, and only
// after it does the request reach the engine.
func TestGatewayResumesAParkedEngine(t *testing.T) {
	shortKeepAlive(t, 100*time.Millisecond)
	card := &wakeCard{total: 24 << 30}
	sock, b := parkDaemon(t, card, 16<<30)
	stub := &wakeStub{wakeDelay: 600 * time.Millisecond}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	// The engine's run: a parked-capable vLLM under a lease.
	adapter, ok := park.For("vllm", "", "")
	if !ok {
		t.Fatal("the vllm adapter is missing")
	}
	engineLog := &syncBuf{}
	var pid int
	runUntilEnd(t, &pid, runner.Options{Socket: sock, Engine: "vllm", Priority: "interactive", Needs: []uint64{8 << 30},
		Park: &adapter, ParkBase: srv.URL, ParkProbe: "/v1/models",
		Grace: 200 * time.Millisecond, Argv: []string{"sleep", "30"}, Stderr: engineLog})

	// Measure, then park it behind a foreground holder that stays.
	deadline := time.Now().Add(5 * time.Second)
	for pid == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the run never attached")
		}
		if st := b.Status(); len(st.Leases) > 0 && st.Leases[0].PID != 0 {
			pid = st.Leases[0].PID
		}
		time.Sleep(10 * time.Millisecond)
	}
	card.set(gpu.Proc{PID: pid, Name: "sleep", Used: 8 << 30})
	// Admission parks only what a card read measured: wait for the broker
	// to see the 8 GiB before anything drains the engine.
	deadline = time.Now().Add(5 * time.Second)
	for {
		if st := b.Status(); len(st.Leases) > 0 && st.Leases[0].Used > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the broker never measured the engine")
		}
		time.Sleep(10 * time.Millisecond)
	}
	holderDone := make(chan *broker.Lease, 1)
	go func() {
		l, err := b.Acquire(context.Background(), broker.Request{Engine: "game", Priority: broker.Foreground}, nil)
		if err != nil {
			holderDone <- nil
			return
		}
		holderDone <- l
	}()
	// The park call runs after the drain; the residual leaves the card
	// with it, and the lease parks.
	deadline = time.Now().Add(5 * time.Second)
	for {
		st := b.Status()
		if len(st.Leases) > 0 && st.Leases[0].State == "parked" {
			break
		}
		if stub.sleeps.Load() > 0 {
			card.set(gpu.Proc{PID: pid, Name: "sleep", Used: 512 << 20})
		}
		if time.Now().After(deadline) {
			t.Fatalf("the engine never parked: %+v\nengine log:\n%s", st.Leases, engineLog.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The gateway: park = "hook" in the entry; the engine answers its
	// model list the whole time.
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slogDiscard(),
		Engines: []config.Engine{{Name: "vllm", Type: "vllm", URL: srv.URL,
			Park: "hook", Serves: []string{"vllm-model"}}}}
	gw := httptest.NewServer(g.Handler())
	defer gw.Close()

	resp := call(t, "POST", gw.URL+"/v1/chat/completions",
		`{"model":"vllm-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	// The wake is held behind the foreground holder; let it go and the
	// wake runs, then the request is proxied.
	go func() {
		hold := <-holderDone
		if hold == nil {
			return
		}
		time.Sleep(300 * time.Millisecond)
		hold.Release()
	}()
	var comments []string
	var data []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, ": berth: loading"):
			comments = append(comments, line)
		case strings.HasPrefix(line, "data: "):
			data = append(data, line)
		}
	}
	if len(comments) == 0 {
		t.Error("no keep-alive comment while the parked engine woke")
	}
	if len(data) != 4 || data[3] != "data: [DONE]" {
		t.Fatalf("engine data = %q", data)
	}
	if gen := stub.nth("generate"); gen == 0 || stub.nth("wake") == 0 || gen < stub.nth("wake") {
		t.Fatalf("the request reached the engine before the wake: wake %d, generate %d", stub.nth("wake"), gen)
	}
	if st := b.Status(); len(st.Leases) != 1 || st.Leases[0].Engine != "vllm" {
		t.Fatalf("leases = %+v, want the resumed engine's one lease", st.Leases)
	}
	g.mu.Lock()
	n := len(g.running)
	g.mu.Unlock()
	if n != 0 {
		t.Fatalf("the gateway started %d engine(s) for a parked one", n)
	}
}

// runUntilEnd starts a berth run on its own goroutine. At cleanup it kills
// the engine's process group (*pid, once the test has read it) and waits for
// Run to return: a Run left going sees its daemon close at cleanup and
// writes its unprotected-run record into a temp dir that is being removed.
func runUntilEnd(t *testing.T, pid *int, o runner.Options) {
	t.Helper()
	exited := make(chan int, 1)
	go func() { exited <- runner.Run(o) }()
	t.Cleanup(func() {
		if *pid > 0 {
			_ = syscall.Kill(-*pid, syscall.SIGKILL)
		}
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
	})
}

func slogDiscard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// statusDaemon is a berthd that answers every status with st.
func statusDaemon(t *testing.T, st proto.Status) string {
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
				_ = conn.Send(proto.Msg{Op: proto.OpStatus, Status: &st})
			}
			c.Close()
		}
	}()
	return sock
}

// A checkpointed engine parks in system RAM behind the front its entry
// names. The gateway resumes it and waits for the wake, and it never starts
// a second run: the front answers reads with a 503 while the engine sleeps,
// so a probe would otherwise look like a dead engine.
func TestCheckpointParkIsResumedThroughItsFront(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "berth.sock")
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var resumes atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conn := proto.NewConn(c)
			m, err := conn.Recv()
			if err != nil {
				c.Close()
				continue
			}
			switch m.Op {
			case proto.OpStatus:
				st := proto.Status{Leases: []proto.Lease{{ID: "m-1", Engine: "m", State: "parked"}}}
				_ = conn.Send(proto.Msg{Op: proto.OpStatus, Status: &st})
			case proto.OpResume:
				resumes.Add(1)
				_ = conn.Send(proto.Msg{Op: proto.OpGranted, Engine: "m"})
			case proto.OpEvents:
				_ = conn.Send(proto.Msg{Op: proto.OpEvent,
					Event: &proto.Event{Kind: proto.EvResumed, Engine: "m"}})
			}
			c.Close()
		}
	}()
	g := &Gateway{Socket: sock, Ready: time.Second, Key: testKey, Log: slogDiscard()}
	e := &config.Engine{Name: "m", Type: "llama-swap", URL: "http://127.0.0.1:1",
		Park: "checkpoint", Front: "127.0.0.1:20000"}
	if err := g.ensure(context.Background(), e, false); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if resumes.Load() != 1 {
		t.Fatalf("resumes = %d, want 1", resumes.Load())
	}
	g.mu.Lock()
	n := len(g.running)
	g.mu.Unlock()
	if n != 0 {
		t.Fatalf("the gateway started %d run(s) for a parked engine", n)
	}
}

// A parked model behind llama-swap wakes at its own front (berth run
// --front), so the gateway sends the request to llama-swap. Another model's
// parked lease in the llama-swap family does not make llama-swap parked.
// An engine whose own lease is parked is still not proxied live: the gateway
// is its front and resumes it first.
func TestParkedLeaseSkipsOnlyItsOwnEngine(t *testing.T) {
	const model = "NInfer-Qwen3.8-27B"
	addr := freeAddr(t)
	go fakeEngine(addr, model, 0)
	for _, tc := range []struct {
		engine, lease, group string
		want                 int
	}{
		{"llama-swap", model, "llama-swap", http.StatusOK},
		{"vllm", "vllm", "vllm", http.StatusNotFound},
	} {
		sock := statusDaemon(t, proto.Status{
			Engines: []proto.Engine{{Name: tc.engine, Type: "llama-swap", URL: "http://" + addr, Up: true, State: "up"}},
			Leases:  []proto.Lease{{ID: tc.lease + "-1", Engine: tc.lease, Group: tc.group, State: "parked"}},
		})
		g := &Gateway{Socket: sock, Ready: 5 * time.Second, Key: testKey}
		gw := httptest.NewServer(g.Handler())
		resp := call(t, "POST", gw.URL+"/v1/chat/completions", fmt.Sprintf(`{"model":%q}`, model))
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		gw.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("%s with %s parked: %d %s, want %d", tc.engine, tc.lease, resp.StatusCode, body, tc.want)
		}
		if tc.want == http.StatusOK && !strings.Contains(string(body), "never collide") {
			t.Fatalf("%s with %s parked: the reply did not come from the engine: %s", tc.engine, tc.lease, body)
		}
	}
}

// queuedGatewayWake leaves the gateway waiting for a parked runner
// while a foreground lease holds the card.
func queuedGatewayWake(t *testing.T) (*broker.Broker, *broker.Lease, *broker.Lease, <-chan error) {
	t.Helper()
	card := &wakeCard{total: 24 << 30}
	sock, b := parkDaemonWithTree(t, card, 16<<30, procs.Fake{Starts: map[int]uint64{101: 7}})
	l, err := b.Acquire(t.Context(), broker.Request{Engine: "vllm", Priority: broker.Interactive}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Release)
	l.Attach(101)
	card.set(gpu.Proc{PID: 101, Name: "vllm", Used: 8 << 30})
	until(t, "measurement", func() bool { return b.Status().Leases[0].Used > 0 })
	granted := make(chan *broker.Lease, 1)
	go func() {
		h, _ := b.Acquire(t.Context(), broker.Request{Engine: "game", Priority: broker.Foreground}, nil)
		granted <- h
	}()
	select {
	case <-l.Drains():
	case <-time.After(time.Second):
		t.Fatal("no initial drain")
	}
	if ok, why := l.Park(); !ok {
		t.Fatal(why)
	}
	l.Parked()
	card.set(gpu.Proc{PID: 101, Name: "vllm", Used: 512 << 20})
	h := <-granted
	if h == nil {
		t.Fatal("game was refused")
	}
	t.Cleanup(h.Release)

	g := &Gateway{Socket: sock, Ready: 2 * time.Second, Log: slogDiscard()}
	done := make(chan error, 1)
	go func() { done <- g.resume(t.Context(), &config.Engine{Name: "vllm"}, false) }()
	until(t, "queued wake", func() bool { return len(b.Status().Waiting) == 1 })
	return b, l, h, done
}

// Dropping a queued wake keeps the lease parked. A fresh wake on that
// very lease must not release the first request to the engine.
func TestDroppedWakeCannotUseTheNextGrant(t *testing.T) {
	b, l, h, done := queuedGatewayWake(t)
	if _, err := b.Queue(l.ID(), broker.QueueDrop, ""); err != nil {
		t.Fatal(err)
	}
	if err := b.Resume("vllm", false); err != nil {
		t.Fatal(err)
	}
	h.Release()
	select {
	case <-l.Resumed():
		l.Awake()
	case <-time.After(time.Second):
		t.Fatal("the fresh wake was not granted")
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "dropped from the queue") {
		t.Fatalf("first wake returned %v, want the operator's refusal", err)
	}
}

func TestWakeEndsWithItsRun(t *testing.T) {
	for _, end := range []string{"released", "parked again", "drain refused"} {
		t.Run(end, func(t *testing.T) {
			b, l, h, done := queuedGatewayWake(t)
			if end == "released" {
				l.Release()
			} else {
				h.Release()
				select {
				case <-l.Resumed():
				case <-time.After(time.Second):
					t.Fatal("no resume")
				}
				// A second drain waits for the runner's probe before it
				// can either park the engine again or refuse the drain.
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() {
					next, _ := b.Acquire(ctx, broker.Request{Engine: "next", Priority: broker.Foreground}, nil)
					if next != nil {
						next.Release()
					}
				}()
				select {
				case <-l.Drains():
				case <-time.After(time.Second):
					t.Fatal("no second drain")
				}
				l.Awake()
				events, _, _ := b.Events(0, false)
				for _, e := range events {
					if e.Kind == proto.EvResumed && e.Lease == l.ID() {
						t.Fatal("gateway told to proxy while the drain was still pending")
					}
				}
				if end == "drain refused" {
					l.DrainRefused("could not read the job boundary")
					if err := <-done; err != nil {
						t.Fatalf("runner is ready but the gateway got %v", err)
					}
					return
				}
				if ok, why := l.Park(); !ok {
					t.Fatal(why)
				}
				l.Parked()
			}
			if err := <-done; err == nil || !strings.Contains(err.Error(), end) {
				t.Fatalf("wake ended with %v, want %q", err, end)
			}
		})
	}
}

// A parked engine can answer its model list even when a training holds
// the card. A refused wake must keep the request away from that engine.
func TestTrainingStopsWakeAtTheGateway(t *testing.T) {
	card := &wakeCard{total: 24 << 30}
	sock, b := parkDaemonWithTree(t, card, 16<<30, procs.Fake{Starts: map[int]uint64{101: 7}})
	l, err := b.Acquire(t.Context(), broker.Request{Engine: "vllm", Priority: broker.Interactive}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	l.Attach(101)
	card.set(gpu.Proc{PID: 101, Name: "vllm", Used: 8 << 30})
	until(t, "measurement", func() bool { return b.Status().Leases[0].Used > 0 })
	granted := make(chan *broker.Lease, 1)
	go func() {
		h, _ := b.Acquire(t.Context(), broker.Request{Engine: "train", Training: true}, nil)
		granted <- h
	}()
	until(t, "drain", func() bool { return b.Status().Leases[0].State == "draining" })
	if ok, why := l.Park(); !ok {
		t.Fatal(why)
	}
	l.Parked()
	card.set(gpu.Proc{PID: 101, Name: "vllm", Used: 512 << 20})
	h := <-granted
	if h == nil {
		t.Fatal("training was refused")
	}
	defer h.Release()

	var hits atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			hits.Add(1)
		}
		fmt.Fprint(w, `{"data":[{"id":"chat"}]}`)
	}))
	defer engine.Close()
	g := &Gateway{Socket: sock, Ready: time.Second, Key: testKey, Log: slogDiscard(),
		Engines: []config.Engine{{Name: "vllm", Type: "vllm", URL: engine.URL, Park: "hook", Serves: []string{"chat"}}}}
	gw := httptest.NewServer(g.Handler())
	defer gw.Close()
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/v1/chat/completions", `{"model":"chat","messages":[{"role":"user","content":"hi"}]}`, http.StatusServiceUnavailable},
		{"/v1/berth/yield", `{"engine":"vllm","end":true}`, http.StatusConflict},
	} {
		r := call(t, "POST", gw.URL+tc.path, tc.body)
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || r.StatusCode != tc.want || !strings.Contains(string(body), "locked for training by train") {
			t.Errorf("%s: %d %s, %v", tc.path, r.StatusCode, body, err)
		}
	}
	if hits.Load() != 0 || len(b.Status().Waiting) != 0 {
		t.Errorf("forwarded %d requests and left %v queued", hits.Load(), b.Status().Waiting)
	}
}

// A sleeping engine can stay in berthd's live list and answer probes
// throughout its wake. Both routes must still wait for the runner.
func TestListedEngineWaitsForAwake(t *testing.T) {
	for _, kind := range []string{"vllm", "comfyui"} {
		t.Run(kind, func(t *testing.T) {
			b := broker.New(broker.Config{Log: slogDiscard(), JuggleWindow: -1},
				&wakeCard{total: 24 << 30}, procs.Fake{Starts: map[int]uint64{100: 7}})
			b.Tick(t.Context())
			game, err := b.Acquire(t.Context(), broker.Request{Engine: "game", Pinned: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			l, err := b.Reattach(broker.Request{Engine: kind, Needs: 8 << 30, Parked: true}, 100, 7)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Release()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"data":[{"id":"m"}],"queue_running":[],"queue_pending":[]}`)
			}))
			defer srv.Close()
			check := func(phase string, live bool) {
				t.Helper()
				st := b.Status()
				st.Engines = []proto.Engine{{Name: kind, Type: kind, URL: srv.URL, Up: true}}
				g := &Gateway{Socket: statusDaemon(t, st), Engines: []config.Engine{
					{Name: kind, Type: kind, URL: srv.URL, Park: "hook", Serves: []string{"m"}},
				}}
				var got target
				var ok bool
				if kind == "comfyui" {
					got, ok = g.comfyTarget(t.Context(), true)
				} else {
					got, ok = g.resolve(t.Context(), "m", "")
				}
				if !ok || got.live != live || (!live && got.engine == nil) {
					t.Errorf("%s: target %+v, ok %v, want live %v", phase, got, ok, live)
				}
				if kind == "vllm" {
					g.Engines[0].Serves = nil // listed by the engine alone
					got, ok = g.resolve(t.Context(), "m", "")
					if !ok || got.live != live || (!live && got.engine == nil) {
						t.Errorf("%s, listed only: target %+v, ok %v, want live %v", phase, got, ok, live)
					}
				}
			}
			check("parked", false)
			if err := b.Resume(kind, false); err != nil {
				t.Fatal(err)
			}
			check("queued", false)
			game.Release()
			b.Tick(t.Context())
			select {
			case <-l.Resumed():
			default:
				t.Fatal("not granted")
			}
			check("granted", false)
			l.Awake()
			check("awake", true)
		})
	}
}

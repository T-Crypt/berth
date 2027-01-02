// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runner"
)

// A background engine (a tagger) runs while the card is free, a foreground
// request drains it, it stays out while that request's engine holds the
// card, and it comes back once the card has been free for its idle_after.
func TestBackgroundEngineRunsOnlyWhileTheCardIsFree(t *testing.T) {
	sock, b := daemon(t)
	addr := freeAddr(t)
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Engines: []config.Engine{{Name: "tagger", Type: "llamacpp", URL: "http://" + addr,
			Start:      []string{"env", "BERTH_GW_ENGINE=" + addr + ",tagger-model", os.Args[0]},
			Background: true, IdleAfter: config.Duration{Duration: 300 * time.Millisecond}}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.Background(ctx, 50*time.Millisecond)

	holds := func(engine, prio string) func() bool {
		return func() bool {
			ls := b.Status().Leases
			return len(ls) == 1 && ls[0].Engine == engine && ls[0].State == "active" && ls[0].Priority == prio
		}
	}
	until(t, "the tagger to start at batch on a free card", holds("tagger", "batch"))

	chat := make(chan int, 1)
	go func() {
		chat <- runner.Run(runner.Options{Socket: sock, Engine: "chat", Priority: "foreground",
			Grace: 200 * time.Millisecond, Argv: []string{"sleep", "1.5"}, Stderr: io.Discard})
	}()
	until(t, "the chat engine to take the card from the tagger", holds("chat", "foreground"))

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		st := b.Status()
		for _, l := range append(st.Leases, st.Waiting...) {
			if l.Engine == "tagger" {
				t.Fatalf("the tagger asked for the card while chat held it: leases %+v, waiting %+v", st.Leases, st.Waiting)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if code := <-chat; code != 0 {
		t.Fatalf("chat exit %d", code)
	}
	freed := time.Now()
	until(t, "the tagger to come back on the free card", holds("tagger", "batch"))
	if back := time.Since(freed); back < 250*time.Millisecond {
		t.Fatalf("the tagger came back %s after the card freed, before its idle_after", back)
	}
}

// A background engine outside its window is not started at all: it would
// only sit in the queue as a waiter all day. Its neighbour on the same card,
// with no window, starts as it always did.
func TestBackgroundEngineStaysOutSideItsWindow(t *testing.T) {
	sock, b := daemon(t)
	addr := freeAddr(t)
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Engines: []config.Engine{
			{Name: "tagger", Type: "llamacpp", URL: "http://" + addr,
				Start:      []string{"env", "BERTH_GW_ENGINE=" + addr + ",tagger-model", os.Args[0]},
				Background: true, IdleAfter: config.Duration{Duration: 200 * time.Millisecond},
				Window: windowFrom(6*60, 60)},
			{Name: "indexer", Type: "llamacpp", URL: "http://" + addr,
				Start:      []string{"env", "BERTH_GW_ENGINE=" + addr + ",indexer-model", os.Args[0]},
				Background: true, IdleAfter: config.Duration{Duration: 200 * time.Millisecond}}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.Background(ctx, 50*time.Millisecond)

	// The Background loop takes one engine per pass, in file order, so the
	// tagger is declined and the indexer starts.
	until(t, "the windowless indexer to start at batch on a free card", func() bool {
		ls := b.Status().Leases
		return len(ls) == 1 && ls[0].Engine == "indexer" && ls[0].State == "active"
	})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		st := b.Status()
		for _, l := range append(st.Leases, st.Waiting...) {
			if l.Engine == "tagger" {
				t.Fatalf("the tagger asked for the card outside its window: leases %+v, waiting %+v", st.Leases, st.Waiting)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Give the window its hours: the same engine starts the moment the card has
// been free for its idle_after.
func TestBackgroundEngineStartsInsideItsWindow(t *testing.T) {
	sock, b := daemon(t)
	addr := freeAddr(t)
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Engines: []config.Engine{{Name: "tagger", Type: "llamacpp", URL: "http://" + addr,
			Start:      []string{"env", "BERTH_GW_ENGINE=" + addr + ",tagger-model", os.Args[0]},
			Background: true, IdleAfter: config.Duration{Duration: 200 * time.Millisecond},
			Window: windowFrom(-6*60, 12*60)}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.Background(ctx, 50*time.Millisecond)
	until(t, "the tagger to start inside its window", func() bool {
		ls := b.Status().Leases
		return len(ls) == 1 && ls[0].Engine == "tagger" && ls[0].State == "active"
	})
}

// While ComfyUI on gpu0 is still answering its probe, only gpu1 is
// available for background work. The tagger names gpu0 by PCI address.
func TestQueuedWorkflowGetsItsCardBeforeBackground(t *testing.T) {
	sock, _ := twoCards(t)
	resume := make(chan struct{})
	var probing, posted, tagger, early atomic.Bool
	var indexer atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/queue":
			probing.Store(true)
			select {
			case <-resume:
			case <-r.Context().Done():
			}
		case "/prompt":
			posted.Store(true)
			_, _ = io.WriteString(w, `{"prompt_id":"submitted"}`)
		case "/tagger/v1/models":
			if !posted.Load() {
				early.Store(true)
			}
			tagger.Store(true)
		case "/indexer/v1/models":
			indexer.Add(1)
		}
	}))
	defer srv.Close()
	idle := config.Duration{Duration: time.Millisecond}
	g := &Gateway{Socket: sock, Log: slogDiscard(), Engines: []config.Engine{
		{Name: "paint", Type: "comfyui", GPU: "gpu0", URL: srv.URL, OnBusy: "queue", Start: []string{"unused"}},
		{Name: "tagger", Type: "llamacpp", GPU: "0000:01:00.0", URL: srv.URL + "/tagger", Start: []string{"unused"}, Background: true, IdleAfter: idle},
		{Name: "indexer", Type: "llamacpp", GPU: "gpu1", URL: srv.URL + "/indexer", Start: []string{"unused"}, Background: true, IdleAfter: idle},
	}, deferred: &deferredBook{Jobs: []deferredJob{{ID: "berth-1", Engine: "paint", Body: []byte("{}")}}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go g.Background(ctx, 10*time.Millisecond)
	until(t, "the indexer on gpu1 during the probe", func() bool { return probing.Load() && indexer.Load() >= 2 })
	close(resume)
	until(t, "the tagger on gpu0 after submission", func() bool { return posted.Load() && tagger.Load() })
	if early.Load() {
		t.Error("the tagger reached gpu0 before the queued workflow")
	}
}

// windowFrom is a window that starts offset minutes from the minute the
// gateway's clock reads and lasts span of them: the loop reads time.Now, so
// a test says where the window sits against now rather than pinning it. Six
// hours of slack either way keeps the verdict stable however long it runs.
type taggerProbe chan time.Time

func (p taggerProbe) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "tagger" {
		select {
		case p <- time.Now():
		default:
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestBackgroundObservesEveryCardOnEveryPoll(t *testing.T) {
	for _, mode := range []string{"closed window", "another engine started", "free before opening"} {
		t.Run(mode, func(t *testing.T) {
			free := &proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Scheduled: true}}}
			held := *free
			held.Leases = []proto.Lease{{Card: "gpu1", Engine: "game", Pinned: true, State: "active"}}
			var status atomic.Pointer[proto.Status]
			status.Store(free)
			sock := liveStatusDaemon(t, &status)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				probes := make(taggerProbe, 1)
				g := &Gateway{Socket: sock, Log: slogDiscard(), Client: &http.Client{Transport: probes}}
				tag := config.Engine{Name: "tagger", GPU: "gpu1", Type: "llamacpp", URL: "http://tagger", Start: []string{"unused"},
					Background: true, IdleAfter: config.Duration{Duration: 75 * time.Second}}
				// The 65 s poll sees a hold. The next free sample is at 70 s.
				want := 145 * time.Second
				switch mode {
				case "closed window":
					tag.Window = windowFrom(2, minutesDay-1) // closed from 60 s to 120 s
				case "another engine started":
					g.Engines = []config.Engine{{Name: "indexer", GPU: "gpu0", Type: "llamacpp", URL: "http://indexer", Start: []string{"unused"},
						Background: true, IdleAfter: config.Duration{Duration: time.Minute}}} // starts at 65 s
				case "free before opening":
					tag.Window = windowFrom(2, 5)
					want = 120 * time.Second
				}
				g.Engines = append(g.Engines, tag)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go g.Background(ctx, 5*time.Second)
				time.Sleep(62 * time.Second)
				if mode != "free before opening" {
					status.Store(&held)
				}
				time.Sleep(5 * time.Second)
				status.Store(free)
				select {
				case at := <-probes:
					if got := at.Sub(start); got != want {
						t.Errorf("tagger first probed after %s, want %s", got, want)
					}
				case <-time.After(3 * time.Minute):
					t.Fatal("tagger never started")
				}
			})
		})
	}
}

// windowFrom is a window that starts offset minutes from the minute the
// gateway's clock reads and lasts span of them: the loop reads time.Now, so
// a test says where the window sits against now rather than pinning it. Six
// hours of slack either way keeps the verdict stable however long it runs.
func windowFrom(offset, span int) proto.Window {
	n := time.Now()
	m := n.Hour()*60 + n.Minute()
	return proto.Window{Start: (m + offset + minutesDay) % minutesDay, End: (m + offset + span + minutesDay) % minutesDay}
}

const minutesDay = 24 * 60

// A sized lease that can never fit must not consume every idle turn on
// the card. The next background engine uses the same idle clock.
func TestBackgroundSkipsAnOversizedEngine(t *testing.T) {
	sock, b := daemon(t)
	background := func(name string, mib uint64) config.Engine {
		addr := freeAddr(t)
		return config.Engine{Name: name, Type: "llamacpp", URL: "http://" + addr,
			Start:      []string{"env", "BERTH_GW_ENGINE=" + addr + "," + name, os.Args[0]},
			Background: true, NeedsMiB: config.MiBs{mib}, IdleAfter: config.Duration{Duration: 50 * time.Millisecond}}
	}
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slogDiscard(),
		Engines: []config.Engine{background("big", 32768), background("small", 4096)}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go g.Background(ctx, 20*time.Millisecond)

	until(t, "the smaller background engine to get the idle card", func() bool {
		st := b.Status()
		if st.Counters.Refused > 0 {
			t.Fatal("attempted the oversized engine on a free card")
		}
		return len(st.Leases) == 1 && st.Leases[0].Engine == "small" &&
			st.Leases[0].Priority == "batch" && st.Leases[0].State == "active"
	})
}

// A failed start can be retried after its cooldown. While it waits,
// the next engine on that card still gets its own idle_after.
type backgroundProbe chan time.Time

func (p backgroundProbe) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "first" {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}
	select {
	case p <- time.Now():
	default:
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestBackgroundUsesIdleTimeDuringCooldown(t *testing.T) {
	sock := statusDaemon(t, proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}}})
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		probes := make(backgroundProbe, 1)
		engine := func(name string, idle time.Duration) config.Engine {
			return config.Engine{Name: name, Type: "llamacpp", URL: "http://" + name, GPU: "gpu0", Start: []string{"unused"},
				Background: true, IdleAfter: config.Duration{Duration: idle}}
		}
		g := &Gateway{Socket: sock, Log: slogDiscard(), Client: &http.Client{Transport: probes},
			Engines: []config.Engine{engine("first", 2*time.Second), engine("second", 4*time.Second)},
			failed:  map[string]*failure{"first": {n: 1, until: start.Add(startCooldown), err: &startError{code: "start_failed"}}}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go g.Background(ctx, time.Second)
		// The card is first seen free at 1s. The first engine is cooling
		// until 15s. The second should be considered at 1s + 4s.
		select {
		case when := <-probes:
			if elapsed := when.Sub(start); elapsed != 5*time.Second {
				t.Errorf("second engine probed after %s, want 5s", elapsed)
			}
		case <-time.After(10 * time.Second):
			t.Error("first engine spent the idle time during cooldown")
		}
	})
}

// Two engines share an idle card, but starting the first would leave too
// little host RAM. The second still gets its turn after its own idle time.
type idleRAMProbe chan time.Time

func (p idleRAMProbe) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "large" {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}
	select {
	case p <- time.Now():
	default:
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestBackgroundKeepsIdleTimeWhenRAMIsLow(t *testing.T) {
	sock := statusDaemon(t, proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}}})
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		probes := make(idleRAMProbe, 1)
		engine := func(name string, mib uint64, idle time.Duration) config.Engine {
			return config.Engine{Name: name, Type: "llamacpp", URL: "http://" + name, GPU: "gpu0", Start: []string{"unused"},
				NeedsRAMMiB: mib, Background: true, IdleAfter: config.Duration{Duration: idle}}
		}
		g := &Gateway{Socket: sock, Log: slogDiscard(), Client: &http.Client{Transport: probes},
			HeadroomFloor: 2 << 30, MemAvailable: func() (uint64, bool) { return 4 << 30, true },
			Engines: []config.Engine{engine("large", 4096, 2*time.Second), engine("small", 2048, 4*time.Second)}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go g.Background(ctx, time.Second)
		// The card is first seen free at 1s. Only small fits at 1s + 4s.
		select {
		case when := <-probes:
			if elapsed := when.Sub(start); elapsed != 5*time.Second {
				t.Errorf("small engine probed after %s, want 5s", elapsed)
			}
		case <-time.After(10 * time.Second):
			t.Error("a refused start spent the idle time of the smaller engine")
		}
	})
}

type pendingBackgroundProbe struct {
	calls   chan string
	release chan struct{}
}

func (p pendingBackgroundProbe) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls <- r.URL.Host
	if r.URL.Host == "first" {
		<-p.release
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

// The first engine is still answering its initial probe. Its lease is
// not yet visible. A second GPU can start work, but the same GPU named
// by address must wait for that probe.
func TestBackgroundWaitsForAnOverlappingStart(t *testing.T) {
	sock := statusDaemon(t, proto.Status{GPUs: []proto.GPU{
		{Card: "gpu0", Addr: "0000:01:00.0", Scheduled: true},
		{Card: "gpu1", Addr: "0000:02:00.0", Scheduled: true},
	}})
	synctest.Test(t, func(t *testing.T) {
		p := pendingBackgroundProbe{make(chan string, 8), make(chan struct{})}
		defer close(p.release)
		engine := func(name, card string) config.Engine {
			return config.Engine{Name: name, Type: "llamacpp", URL: "http://" + name, GPU: card, Start: []string{"unused"},
				Background: true, IdleAfter: config.Duration{Duration: 2 * time.Second}}
		}
		g := &Gateway{Socket: sock, Log: slogDiscard(), Client: &http.Client{Transport: p},
			Engines: []config.Engine{engine("first", "gpu0"), engine("same", "0000:01:00.0"), engine("other", "gpu1")}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go g.Background(ctx, time.Second)
		for _, want := range []string{"first", "other"} {
			select {
			case got := <-p.calls:
				if got != want {
					t.Errorf("background probe %q, want %q", got, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("no probe for %q", want)
			}
		}
	})
}

// An already running router can answer without a child holding the card.
// Probing it at every idle interval must not starve the next engine.
type idleTaggerProbe chan time.Time

func (p idleTaggerProbe) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "tagger" {
		select {
		case p <- time.Now():
		default:
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestBackgroundSkipsAnOnlineRouter(t *testing.T) {
	sock := statusDaemon(t, proto.Status{
		GPUs:    []proto.GPU{{Card: "gpu0", Scheduled: true}},
		Engines: []proto.Engine{{Name: "router", Type: "llama-swap", URL: "http://router", Up: true}},
	})
	synctest.Test(t, func(t *testing.T) {
		probes := make(idleTaggerProbe, 1)
		g := &Gateway{Socket: sock, Log: slogDiscard(), Client: &http.Client{Transport: probes}, Engines: []config.Engine{
			{Name: "router", Type: "llama-swap", URL: "http://router", Background: true, Start: []string{"unused"}, IdleAfter: config.Duration{Duration: 2 * time.Second}},
			{Name: "tagger", Type: "llamacpp", URL: "http://tagger", Background: true, Start: []string{"unused"}, IdleAfter: config.Duration{Duration: 4 * time.Second}},
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		go g.Background(ctx, time.Second)
		select {
		case when := <-probes:
			// First free poll at 1s, then the tagger's own four seconds.
			if elapsed := when.Sub(start); elapsed != 5*time.Second {
				t.Errorf("tagger probed after %s, want 5s", elapsed)
			}
		case <-time.After(10 * time.Second):
			t.Error("the online router spent the idle time of the tagger")
		}
	})
}

// Two ComfyUI engines can queue jobs on different cards. A new workflow
// on one of them must not reset the other's turn.
func TestDeferredCardsKeepEachEnginesTurn(t *testing.T) {
	st := &proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}, {Card: "gpu1", Scheduled: true}}}
	g := &Gateway{Engines: []config.Engine{
		{Name: "paint", Type: "comfyui", GPU: "gpu0", OnBusy: "queue"},
		{Name: "ink", Type: "comfyui", GPU: "gpu1", OnBusy: "queue"},
	}, deferred: &deferredBook{Jobs: []deferredJob{
		{ID: "first", Engine: "paint"}, {ID: "second", Engine: "ink"},
		{ID: "done", Engine: "ink", Prompt: "submitted"}, {ID: "last", Engine: "paint"},
	}}}
	got := g.deferredCards(st, false)
	if len(got) != 2 || got["gpu0"] != "last" || got["gpu1"] != "second" {
		t.Fatalf("pending jobs by card: %v", got)
	}
}

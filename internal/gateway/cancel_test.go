// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

// What the gateway does when a client leaves, when an engine stalls and when
// a wait runs past its estimate.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runner"
)

// eventually waits up to 5 s for ok.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within 5 s: %s", what)
		}
	}
}

// leaver sends a request whose client can leave. done closes when the
// client's side of it is over.
func leaver(t *testing.T, url, body string) (leave context.CancelFunc, done chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testKey)
	done = make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			readAll(resp)
		}
	}()
	return cancel, done
}

// queuedGateway is a gateway whose engine e waits in line behind a pinned
// hold until release is called.
func queuedGateway(t *testing.T, e config.Engine) (url string, b *broker.Broker, release func()) {
	t.Helper()
	sock, b := daemon(t)
	hold, err := b.Acquire(context.Background(), broker.Request{Engine: "game", Priority: broker.Hold, Pinned: true, Wait: time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hold.Release)
	addr := freeAddr(t)
	t.Setenv("BERTH_GW_ENGINE", addr+",m,100ms")
	e.Name, e.URL, e.Start, e.Serves = "e", "http://"+addr, []string{os.Args[0]}, []string{"m"}
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slogDiscard(), Engines: []config.Engine{e}}
	gw := httptest.NewServer(g.Handler())
	t.Cleanup(gw.Close)
	return gw.URL, b, hold.Release
}

func inLine(b *broker.Broker, n int) func() bool {
	return func() bool { return len(b.Status().Waiting) == n }
}

// A client leaves during the first liveness probe. The failed probe
// must not send the request through cold-start admission.
func TestClientLeavesDuringInitialProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer up.Close()

	// A cold start here would be refused for lack of RAM.
	g := guardGateway(t, 1<<30, true, 4096, "")
	e := &g.Engines[0]
	e.URL = up.URL
	if err := g.ensure(ctx, e, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("client left during the probe, got %v, want cancellation", err)
	}
}

// The last client to leave a start that is still in line takes the start out
// of the line. A client that stays keeps it, and one that comes back starts
// the engine again with no cooldown.
func TestQueuedStartEndsWithItsLastClient(t *testing.T) {
	for _, body := range []string{`{"model":"m"}`, `{"model":"m","stream":true}`} {
		url, b, release := queuedGateway(t, config.Engine{})
		url += "/v1/chat/completions"
		leave1, _ := leaver(t, url, body)
		eventually(t, "the start is in line", inLine(b, 1))
		leave2, _ := leaver(t, url, body)
		time.Sleep(300 * time.Millisecond) // the second request joins the start
		leave1()
		time.Sleep(500 * time.Millisecond)
		if !inLine(b, 1)() {
			t.Fatalf("%s: the start left the line while a client still waited", body)
		}
		leave2()
		eventually(t, "the start left the line", inLine(b, 0))
		time.AfterFunc(300*time.Millisecond, release)
		resp := call(t, "POST", url, body)
		if got := readAll(resp); resp.StatusCode != http.StatusOK || !strings.Contains(got, "never collide") {
			t.Fatalf("%s: a client that came back got %d %s", body, resp.StatusCode, got)
		}
	}
}

// A client that leaves before its start is even in line does not leave the
// start behind.
func TestAStartEndsWithAClientThatLeavesAtOnce(t *testing.T) {
	url, b, _ := queuedGateway(t, config.Engine{})
	since := b.Status().LastEvent
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", url+"/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer "+testKey)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		t.Fatalf("answered %d while the card was held", resp.StatusCode)
	}
	eventually(t, "the start joined the line", func() bool { return !inLine(b, 0)() || b.Status().LastEvent > since })
	eventually(t, "the start left the line", inLine(b, 0))
	time.Sleep(500 * time.Millisecond)
	if !inLine(b, 0)() {
		t.Fatal("the start is in line for a client that left")
	}
}

// A request that joins a start in the moment it is withdrawn gets a new
// start, not the old one's end.
func TestARequestDuringTheWithdrawalStartsAgain(t *testing.T) {
	url, b, release := queuedGateway(t, config.Engine{})
	url += "/v1/chat/completions"
	leave, _ := leaver(t, url, `{"model":"m"}`)
	eventually(t, "the start is in line", inLine(b, 1))
	time.AfterFunc(500*time.Millisecond, release)
	leave()
	resp := call(t, "POST", url, `{"model":"m"}`)
	if got := readAll(resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, got)
	}
}

// An engine with a fallback keeps its start: requests that went to the
// fallback already left it, and later ones are meant to land on it.
func TestQueuedStartWithAFallbackStays(t *testing.T) {
	url, b, _ := queuedGateway(t, config.Engine{Fallback: "cpu", FallbackAfter: config.Duration{Duration: time.Minute}})
	leave, done := leaver(t, url+"/v1/chat/completions", `{"model":"m"}`)
	eventually(t, "the start is in line", inLine(b, 1))
	leave()
	<-done
	time.Sleep(500 * time.Millisecond)
	if !inLine(b, 1)() {
		t.Fatal("the start left the line")
	}
}

// Once the start holds the card, a client that leaves does not stop it.
func TestALoadingEngineOutlivesItsClient(t *testing.T) {
	sock, b := daemon(t)
	addr := freeAddr(t)
	t.Setenv("BERTH_GW_ENGINE", addr+",m,1s")
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slogDiscard(),
		Engines: []config.Engine{{Name: "e", URL: "http://" + addr, Start: []string{os.Args[0]}, Serves: []string{"m"}}}}
	gw := httptest.NewServer(g.Handler())
	defer gw.Close()
	leave, _ := leaver(t, gw.URL+"/v1/chat/completions", `{"model":"m"}`)
	eventually(t, "the engine holds the card", func() bool { return len(b.Status().Leases) == 1 })
	leave()
	eventually(t, "the engine answers", func() bool { return g.answers(context.Background(), "http://"+addr) })
}

// A workflow whose client leaves while ComfyUI is in line never runs.
func TestQueuedWorkflowEndsWithItsClient(t *testing.T) {
	url, b, _ := queuedGateway(t, config.Engine{Type: "comfyui"})
	leave, _ := leaver(t, url+"/prompt", `{"prompt":{}}`)
	eventually(t, "the start is in line", inLine(b, 1))
	leave()
	eventually(t, "the start left the line", inLine(b, 0))
}

// The wait for a parked engine's wake ends with its client and at --ready,
// also on a node with no events to read.
func TestWaitForWakeEnds(t *testing.T) {
	sock, _ := daemon(t)
	g := &Gateway{Socket: sock, Ready: 300 * time.Millisecond, Log: slogDiscard()}
	ended := func(ctx context.Context) error {
		ch := make(chan error, 1)
		go func() { ch <- g.waitForWake(ctx, "e", 0, 0) }()
		select {
		case err := <-ch:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("the wait did not end")
			return nil
		}
	}
	var se *startError
	if err := ended(context.Background()); !errors.As(err, &se) || se.code != "not_ready" {
		t.Errorf("past --ready: %v, want not_ready", err)
	}
	g.Ready = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := ended(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("client gone: %v", err)
	}
}

// The gateway sets no limit on an engine that stalls, before its headers or
// in the middle of a stream. The client ends the request, and the engine
// sees the connection close.
func TestAStalledEngineWaitsForTheClient(t *testing.T) {
	for _, when := range []string{"before headers", "mid-stream"} {
		t.Run(when, func(t *testing.T) {
			stalled, gone := make(chan struct{}), make(chan struct{})
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":[{"id":"m"}]}`) })
			mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
				_, _ = r.Body.Read(make([]byte, 1<<10))
				if when == "mid-stream" {
					fmt.Fprint(w, "data: {}\n\n")
					w.(http.Flusher).Flush()
				}
				close(stalled)
				<-r.Context().Done()
				close(gone)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			gw, _ := keyGateway(t, config.Engine{Name: "e", Type: "custom", URL: srv.URL, Serves: []string{"m"}})
			leave, done := leaver(t, gw.URL+"/v1/chat/completions", `{"model":"m","stream":true}`)
			<-stalled
			select {
			case <-done:
				t.Fatal("the gateway ended a stalled request")
			case <-gone:
				t.Fatal("the gateway dropped a stalled engine")
			case <-time.After(700 * time.Millisecond):
			}
			leave()
			select {
			case <-gone:
			case <-time.After(5 * time.Second):
				t.Fatal("the engine still works for a client that left")
			}
		})
	}
}

// The start estimate is advice: a request waits past it, up to --ready.
func TestAWaitRunsPastItsEstimate(t *testing.T) {
	sock := statusDaemon(t, proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}},
		Waiting: []proto.Lease{{Card: "gpu0", Engine: "e", Position: 1, EstimateS: 0.1}}})
	g := &Gateway{Socket: sock, Ready: 700 * time.Millisecond, Log: slogDiscard(),
		running: map[string]*started{"e": {exited: make(chan struct{})}}}
	start := time.Now()
	err := g.ensure(context.Background(), &config.Engine{Name: "e", URL: "http://" + freeAddr(t)}, false)
	var se *startError
	if !errors.As(err, &se) || se.code != "not_ready" || se.queue != 1 || se.estimate != 100*time.Millisecond {
		t.Fatalf("err = %+v", err)
	}
	if took := time.Since(start); took < g.Ready {
		t.Fatalf("the wait ended after %s, before --ready", took)
	}
}

// The first probe finds the engine down. Later probes either fail at
// once or would report success after the request's remaining time.
type readyProbe struct {
	calls int
	slow  bool
}

func (p *readyProbe) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls++
	if p.slow && p.calls > 1 {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(time.Second):
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}
	}
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
}

// A pending start must time out between polls, even inside a health probe.
func TestReadyEndsWhileWaitingForAStart(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "absent.sock")
	for _, slow := range []bool{false, true} {
		t.Run(fmt.Sprintf("slow=%t", slow), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &started{exited: make(chan struct{})}
				g := &Gateway{Socket: sock, Ready: 340 * time.Millisecond,
					Client:  &http.Client{Transport: &readyProbe{slow: slow}},
					running: map[string]*started{"orchard": s}}
				start := time.Now()
				err := g.ensure(t.Context(), &config.Engine{Name: "orchard", URL: "http://orchard.test"}, false)
				took := time.Since(start)
				var se *startError
				if !errors.As(err, &se) || se.code != "not_ready" || took != g.Ready || s.answered {
					t.Fatalf("got %v after %s, answered=%t, want not_ready at %s", err, took, s.answered, g.Ready)
				}
			})
		})
	}
}

// A runner can reach the broker after a short request ends. Its own
// wait finishes before the busy reply. Another caller or a completed
// grant keeps the start alive independently of that reply.
func TestTimeoutWaitsOnlyForItsOwnQueuedStart(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "absent.sock")
	synctest.Test(t, func(t *testing.T) {
		g := &Gateway{Socket: sock}
		e := &config.Engine{Name: "orchard"}
		for _, tc := range []struct {
			waiters int
			granted bool
			want    time.Duration
		}{
			{1, false, 20 * time.Millisecond}, {2, false, 0}, {1, true, 0},
		} {
			s := &started{waiters: tc.waiters, exited: make(chan struct{})}
			if tc.granted {
				s.grantAt = time.Now()
			}
			time.AfterFunc(20*time.Millisecond, func() { close(s.exited) })
			start := time.Now()
			g.finishQueuedStart(t.Context(), e, s)
			if took := time.Since(start); took != tc.want {
				t.Errorf("%d waiters, granted=%t: waited %s, want %s", tc.waiters, tc.granted, took, tc.want)
			}
		}
	})
}

// The broker can expire the lease before the gateway takes its last
// reading. A grant or a different refusal must not reuse an old position.
func TestQueueReportAtExpiry(t *testing.T) {
	prior := &startError{queue: 3, estimate: 44 * time.Second}
	fresh := &startError{queue: 2, estimate: 23 * time.Second}
	none := &startError{code: "not_ready"}
	s := &started{exited: make(chan struct{})}
	if s.deadlineError(none, prior) != none {
		t.Fatal("used an old position while the run was still live")
	}
	s.why = classify("garden", runner.ExitRefused, "berth: refused: gave up after 340ms: next in line", "")
	close(s.exited)
	if s.deadlineError(none, prior) != prior || s.deadlineError(fresh, prior) != fresh {
		t.Fatal("lost the last queue report")
	}
	s.why = classify("garden", runner.ExitRefused, "berth: refused: the operator dropped this waiter", "")
	if s.deadlineError(none, prior) != none {
		t.Fatal("a different refusal used an old position")
	}
}

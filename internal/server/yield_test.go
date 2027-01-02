// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package server_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runner"
	"github.com/T-Crypt/berth/internal/server"
)

// #299 end to end: a ComfyUI job waits on an LLM node, and the LLM waits for
// the card ComfyUI holds. Its drain waits on the job, so neither moves. A
// yield from inside the job lets the drain through, and the LLM gets the card.
func TestYieldBreaksTheComfyUILLMDeadlock(t *testing.T) {
	sock := start(t)
	comfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/queue" {
			fmt.Fprint(w, `{"queue_running":[["1","job"]],"queue_pending":[]}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer comfy.Close()

	comfyui, comfyOut := launch(runner.Options{Socket: sock, Engine: "comfyui", Priority: "foreground",
		DrainComfyUI: comfy.URL, Retry: 20 * time.Millisecond, Grace: 200 * time.Millisecond, Argv: []string{"sleep", "30"}})
	waitFor(t, "comfyui grant", func() bool { return strings.Contains(comfyOut.String(), "granted") })

	llm, llmOut := launch(runner.Options{Socket: sock, Engine: "gemma", Priority: "foreground", Argv: []string{"true"}})
	waitFor(t, "the drain waiting on the job", func() bool {
		return strings.Contains(comfyOut.String(), "waiting for ComfyUI to finish")
	})
	select {
	case code := <-llm:
		t.Fatalf("gemma ended (%d) while the job held the card; stderr:\n%s", code, llmOut.String())
	case <-time.After(500 * time.Millisecond):
	}

	conn, raw, err := server.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := conn.Send(proto.Msg{Op: proto.OpYield, Engine: "comfyui", Yield: 60}); err != nil {
		t.Fatal(err)
	}
	if m, err := conn.Recv(); err != nil || m.Op != proto.OpYield || len(m.Leases) != 1 {
		t.Fatalf("yield reply = %+v, %v", m, err)
	}

	select {
	case code := <-llm:
		if code != 0 {
			t.Fatalf("gemma exit = %d; stderr:\n%s", code, llmOut.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("gemma never got the card after the yield; comfyui:\n%s", comfyOut.String())
	}
	if code := <-comfyui; code != 128+15 {
		t.Fatalf("comfyui exit = %d, want 143 after its drain; stderr:\n%s", code, comfyOut.String())
	}
	if !strings.Contains(comfyOut.String(), "yielded the card from inside its job") {
		t.Fatalf("the run never heard the yield:\n%s", comfyOut.String())
	}
}

// A yield names a leased engine; one that has no lease is refused, so a
// node pointed at the wrong name hears it at once.
func TestYieldWithNoLeaseIsRefused(t *testing.T) {
	sock := start(t)
	conn, raw, err := server.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := conn.Send(proto.Msg{Op: proto.OpYield, Engine: "comfyui", Yield: 60}); err != nil {
		t.Fatal(err)
	}
	m, err := conn.Recv()
	if err != nil || m.Op != proto.OpRefused || !strings.Contains(m.Reason, "no running engine named comfyui") {
		t.Fatalf("reply = %+v, %v", m, err)
	}
}

// Ending a yield while the card is still changing hands has to wait
// for the same wake as an end that finds the engine already parked.
func TestYieldEndDuringParkAndQueuedResume(t *testing.T) {
	for _, when := range []string{"parking", "already queued"} {
		t.Run(when, func(t *testing.T) {
			card := &parkCard{total: 24 << 30}
			sock, b := parkDaemonWithTree(t, card, procs.Fake{Starts: map[int]uint64{101: 7}})
			comfy, err := b.Acquire(t.Context(), broker.Request{Engine: "comfyui", Priority: broker.Interactive, Needs: 8 << 30}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer comfy.Release()
			comfy.Attach(101)
			card.set(gpu.Proc{PID: 101, Name: "comfyui", Used: 8 << 30})
			waitFor(t, "measurement", func() bool { return b.Status().Leases[0].Used > 0 })
			if r := dial(t, sock, proto.Msg{Op: proto.OpYield, Engine: "comfyui", Yield: 60}); r.Op != proto.OpYield {
				t.Fatal(r.Reason)
			}

			granted := make(chan *broker.Lease, 1)
			go func() {
				l, _ := b.Acquire(t.Context(), broker.Request{Engine: "llm", Priority: broker.Foreground}, nil)
				granted <- l
			}()
			waitFor(t, "drain", func() bool { return b.Status().Leases[0].State == "draining" })
			if ok, why := comfy.Park(); !ok {
				t.Fatal(why)
			}
			finish := func() {
				comfy.Parked()
				card.set(gpu.Proc{PID: 101, Name: "comfyui", Used: 512 << 20})
				waitFor(t, "LLM grant", func() bool { return len(granted) > 0 })
			}
			if when == "already queued" {
				finish()
				if err := b.Resume("comfyui", true); err != nil {
					t.Fatal(err)
				}
			}
			end := dial(t, sock, proto.Msg{Op: proto.OpYield, Engine: "comfyui"})
			if end.Op != proto.OpYield || !end.Resume || end.WakeID == 0 {
				t.Fatalf("end = %s, resume = %v, reason = %s", end.Op, end.Resume, end.Reason)
			}
			if id, err := b.ResumeWithID("comfyui", false); err != nil || id != end.WakeID {
				t.Fatalf("joined wake = %d, %v, want %d", id, err, end.WakeID)
			}
			if d := <-comfy.Yields(); d != 0 {
				t.Fatalf("runner still yielded for %s", d)
			}
			if when == "parking" {
				finish()
			}
			if q := b.Status().Waiting; len(q) != 1 || q[0].Engine != "comfyui" {
				t.Fatalf("want one wake, got %+v", q)
			}
			llm := <-granted
			if llm == nil {
				t.Fatal("LLM refused")
			}
			llm.Release()
			select {
			case <-comfy.Resumed():
				comfy.Awake()
				events, _, _ := b.Events(0, false)
				for _, e := range events {
					if e.Kind == proto.EvResumed && e.WakeID == end.WakeID {
						return
					}
				}
				t.Fatalf("missing resumed event for wake %d", end.WakeID)
			case <-time.After(time.Second):
				t.Fatal("no wake after the LLM released")
			}
		})
	}
}

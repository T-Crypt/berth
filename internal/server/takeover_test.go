// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package server_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runner"
	"github.com/T-Crypt/berth/internal/runs"
	"github.com/T-Crypt/berth/internal/server"
)

// usedCard is a 24 GiB card with used bytes held by memory no listed
// process accounts for.
type usedCard struct {
	mu   sync.Mutex
	used uint64
}

func (c *usedCard) set(n uint64) { c.mu.Lock(); c.used = n; c.mu.Unlock() }

func (c *usedCard) Read(context.Context) (gpu.Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return gpu.Snapshot{Total: 24 << 30, Used: c.used, Free: 24<<30 - c.used, At: time.Now()}, nil
}

func daemonOn(t *testing.T, sock string, card gpu.Probe) (*broker.Broker, func()) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := broker.New(broker.Config{Poll: 20 * time.Millisecond, DefaultWait: 5 * time.Second,
		RunsDir: runs.Dir(sock), ReattachWindow: 300 * time.Millisecond, Log: log}, card, procs.System{})
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go b.Run(ctx)
	go func() { _ = server.Serve(ctx, ln, node.One(b), server.Extras{}, log); close(done) }()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return b, stop
}

func live(sock string) []runs.Record { return runs.List(runs.Dir(sock), procs.System{}.StartTime) }

// #300, reported by azrael-229: a run that found no berthd at its start was
// leased a full card when one came back. A newcomer that asks for the same
// memory is refused, so the run waits too, and gets its lease when the card
// has room.
func TestRunThatNeverHeldTheCardWaitsForRoom(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "berth.sock")
	code, out := launch(runner.Options{Socket: sock, Engine: "ghost", Priority: "foreground", Needs: []uint64{14 << 30},
		Retry: 50 * time.Millisecond, Grace: 200 * time.Millisecond, Argv: []string{"sleep", "30"}})
	waitFor(t, "unprotected record", func() bool { return len(live(sock)) == 1 })
	pid := live(sock)[0].PID
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL); <-code })

	c := &usedCard{used: 23 << 30}
	b, _ := daemonOn(t, sock, c)
	waitFor(t, "a refusal for now", func() bool { return strings.Contains(out.String(), "ghost has no lease yet") })
	time.Sleep(200 * time.Millisecond) // several more asks
	if ls := b.Status().Leases; len(ls) != 0 {
		t.Fatalf("leased a full card to a run that never held it: %+v", ls)
	}
	if n := strings.Count(out.String(), "ghost has no lease yet (not on the card yet"); n != 1 {
		t.Fatalf("the same reason was printed %d times:\n%s", n, out.String())
	}

	c.set(1 << 30)
	waitFor(t, "the lease once the card has room", func() bool { return strings.Contains(out.String(), "re-attached ghost") })
}

// The same refusal on the socket, for a run that left no record at all.
func TestReattachWithNoRecordIsRefusedForNow(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "berth.sock")
	b, _ := daemonOn(t, sock, &usedCard{used: 23 << 30})
	waitFor(t, "a first card reading", func() bool { gs := b.Status().GPUs; return len(gs) > 0 })
	eng := exec.Command("sleep", "30")
	if err := eng.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Process.Kill(); _ = eng.Wait() })
	conn, raw, err := server.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	pid := eng.Process.Pid
	if err := conn.Send(proto.Msg{Op: proto.OpReattach, Engine: "ghost", Priority: "foreground",
		Needs: 14 << 30, PID: pid, PIDStart: procs.System{}.StartTime(pid)}); err != nil {
		t.Fatal(err)
	}
	m, err := conn.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if m.Op != proto.OpRefused || !m.Retry {
		t.Fatalf("reply = %+v, want a refusal to retry", m)
	}
}

const wrapperSock = "BERTH_TEST_WRAPPER_SOCK"

var takeoverArgv = []string{"sleep", "31"}

// TestWrapperProcess is no test: with BERTH_TEST_WRAPPER_SOCK set it is a
// berth run of its own process, so a test can kill it and leave its engine.
func TestWrapperProcess(t *testing.T) {
	sock := os.Getenv(wrapperSock)
	if sock == "" {
		t.Skip("a helper for the takeover tests")
	}
	os.Exit(runner.Run(runner.Options{Socket: sock, Engine: "qwen", Priority: "foreground",
		Retry: 50 * time.Millisecond, Grace: time.Second, Argv: takeoverArgv, Stderr: os.Stderr}))
}

// startWrapper runs qwen under a berth run process of its own.
func startWrapper(t *testing.T, sock string) (kill func(), engine runs.Record) {
	t.Helper()
	w := exec.Command(os.Args[0], "-test.run=^TestWrapperProcess$")
	w.Env = append(os.Environ(), wrapperSock+"="+sock)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	kill = func() { once.Do(func() { _ = w.Process.Kill(); _ = w.Wait() }) }
	t.Cleanup(kill)
	waitFor(t, "the engine's record", func() bool { return len(live(sock)) == 1 })
	engine = live(sock)[0]
	t.Cleanup(func() {
		if (procs.System{}).StartTime(engine.PID) == engine.Start {
			_ = syscall.Kill(engine.PID, syscall.SIGKILL)
		}
	})
	return kill, engine
}

// #300: berth run is killed and its engine keeps the card. The supervisor
// starts the same command again. That run takes over the engine it finds
// instead of waiting on it, and drains it like its own.
func TestSameCommandTakesOverAnEngineWithNoRun(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "daemon stays up"
		if restart {
			name = "daemon restarts"
		}
		t.Run(name, func(t *testing.T) {
			sock := filepath.Join(t.TempDir(), "berth.sock")
			b, stop := daemonOn(t, sock, &usedCard{used: 1 << 30})
			kill, engine := startWrapper(t, sock)
			waitFor(t, "the first lease", func() bool { return len(b.Status().Leases) == 1 })
			kill()
			if restart {
				stop()
				b, _ = daemonOn(t, sock, &usedCard{used: 1 << 30})
			}

			code, out := launch(runner.Options{Socket: sock, Engine: "qwen", Priority: "foreground",
				Retry: 50 * time.Millisecond, Grace: time.Second, Argv: takeoverArgv})
			waitFor(t, "the takeover", func() bool { return strings.Contains(out.String(), "took over qwen") })
			waitFor(t, "one lease on the same engine", func() bool {
				ls := b.Status().Leases
				return len(ls) == 1 && ls[0].PID == engine.PID && ls[0].State == "active"
			})
			waitFor(t, "a record that names the new run", func() bool {
				l := live(sock)
				return len(l) == 1 && l[0].Wrapper == os.Getpid() && l[0].PID == engine.PID && l[0].Reason == ""
			})

			next, out2 := launch(runner.Options{Socket: sock, Engine: "comfyui", Priority: "foreground", Argv: []string{"true"}})
			if c := <-code; c != 0 {
				t.Fatalf("exit after a drain = %d; stderr:\n%s", c, out.String())
			}
			if (procs.System{}).StartTime(engine.PID) == engine.Start {
				t.Fatal("the drain left the taken-over engine running")
			}
			if c := <-next; c != 0 {
				t.Fatalf("the waiter's exit = %d; stderr:\n%s", c, out2.String())
			}
		})
	}
}

// Another command is another engine, and a live berth run keeps its own.
func TestNoTakeoverWithoutAMatch(t *testing.T) {
	t.Run("another command", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "berth.sock")
		daemonOn(t, sock, &usedCard{used: 1 << 30})
		kill, engine := startWrapper(t, sock)
		kill()
		code, out := launch(runner.Options{Socket: sock, Engine: "qwen", Priority: "foreground", Argv: []string{"true"}})
		if c := <-code; c != 0 || strings.Contains(out.String(), "took over") {
			t.Fatalf("exit %d; stderr:\n%s", c, out.String())
		}
		if (procs.System{}).StartTime(engine.PID) != engine.Start {
			t.Fatal("the other engine did not survive")
		}
	})
	t.Run("a live run", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "berth.sock")
		daemonOn(t, sock, &usedCard{used: 1 << 30})
		_, engine := startWrapper(t, sock)
		code, out := launch(runner.Options{Socket: sock, Engine: "qwen", Priority: "batch", Wait: 300 * time.Millisecond, Argv: takeoverArgv})
		if c := <-code; c != runner.ExitRefused || strings.Contains(out.String(), "took over") {
			t.Fatalf("exit %d; stderr:\n%s", c, out.String())
		}
		if (procs.System{}).StartTime(engine.PID) != engine.Start {
			t.Fatal("the engine did not survive")
		}
	})
}

// berthd says "not yet" to an engine that never had a lease while a leased
// run is still due. The new run asks again: the card would be granted to it
// after the window, and it would start a second copy beside the first.
func TestTakeoverRefusedForNowStartsNoSecondCopy(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "berth.sock")
	kill, engine := startWrapper(t, sock) // no berthd: it starts unleased
	kill()
	due := exec.Command("sleep", "30")
	if err := due.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = due.Process.Kill(); _ = due.Wait() })
	pid := due.Process.Pid
	if _, err := runs.Write(runs.Dir(sock), runs.Record{Engine: "other", PID: pid, Start: procs.System{}.StartTime(pid), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b, _ := daemonOn(t, sock, &usedCard{used: 1 << 30})
	code, out := launch(runner.Options{Socket: sock, Engine: "qwen", Priority: "foreground",
		Retry: 50 * time.Millisecond, Grace: time.Second, Argv: takeoverArgv})
	waitFor(t, "a refusal for now", func() bool { return strings.Contains(out.String(), "asking again") })
	waitFor(t, "the takeover", func() bool { return strings.Contains(out.String(), "took over qwen") })
	if ls := b.Status().Leases; len(ls) != 1 || ls[0].PID != engine.PID {
		t.Fatalf("leases = %+v, want one, on pid %d", ls, engine.PID)
	}
	_ = syscall.Kill(engine.PID, syscall.SIGTERM)
	<-code
}

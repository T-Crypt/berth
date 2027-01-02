// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/server"
)

// berth hold --gpu holds the card it names on a node of several, and leaves
// the others to their engines.
func TestHoldTakesTheCardItNames(t *testing.T) {
	isolate(t)
	for _, tc := range []struct {
		gpu  string
		want []bool // held, per card
	}{
		{"gpu1", []bool{false, true, false}},
		{"gpu0,gpu2", []bool{true, false, true}},
		{"", []bool{true, false, false}},
	} {
		sock, brokers := serveNode(t, "gpu0", "gpu1", "gpu2")
		args := []string{"hold", "--socket", sock, "--for", "1s", "--reason", "game"}
		if tc.gpu != "" {
			args = append(args, "--gpu", tc.gpu)
		}
		done := make(chan string, 1)
		go func() { _, _, errOut := runCLI(t, args...); done <- errOut }()
		held := func(b int) bool { return slices.Contains(leaseNames(brokers[b]), "hold:game") }
		waitUntil(t, func() bool {
			for i, want := range tc.want {
				if want && !held(i) {
					return false
				}
			}
			return true
		})
		for i, want := range tc.want {
			if !want && held(i) {
				t.Errorf("--gpu %q: gpu%d is held too", tc.gpu, i)
			}
		}
		if errOut := <-done; !strings.Contains(errOut, "hold released") {
			t.Errorf("--gpu %q: the hold did not end cleanly: %q", tc.gpu, errOut)
		}
	}
}

// berth hold refuses a --gpu no card can be, before berthd is asked.
func TestHoldRefusesABadGPU(t *testing.T) {
	isolate(t)
	sock, brokers := serveNode(t, "gpu0", "gpu1")
	for _, bad := range []string{"card one", "gpu1,gpu1"} {
		code, _, errOut := runCLI(t, "hold", "--socket", sock, "--gpu", bad)
		if code == ExitOK || !strings.Contains(errOut, "gpu") {
			t.Errorf("--gpu %q: exit = %d, stderr %q; want a refusal naming the card", bad, code, errOut)
		}
	}
	for i, b := range brokers {
		if n := leaseNames(b); len(n) > 0 {
			t.Errorf("gpu%d holds %v after a refused hold", i, n)
		}
	}
}

// berth hold --gpu names a card berthd does not have: refused, nothing held.
func TestHoldRefusesACardTheNodeLacks(t *testing.T) {
	isolate(t)
	sock, _ := serveNode(t, "gpu0", "gpu1")
	code, _, errOut := runCLI(t, "hold", "--socket", sock, "--gpu", "gpu7", "--wait", "1s", "--for", "1s")
	if code == ExitOK || !strings.Contains(errOut, "no card gpu7") {
		t.Errorf("exit = %d, stderr %q; want a refusal that names gpu7", code, errOut)
	}
}

type holdNotice struct {
	text strings.Builder
	stop context.CancelFunc
}

func (w *holdNotice) Write(p []byte) (int, error) {
	n, err := w.text.Write(p)
	if strings.Contains(w.text.String(), " held as ") {
		w.stop()
	}
	return n, err
}

// Shut the daemon down after the CLI has announced its grant. The socket
// carries the lease, so its loss ends the hold even with time left.
func TestHoldReportsDaemonExit(t *testing.T) {
	isolate(t)
	sock := filepath.Join(t.TempDir(), "b.sock")
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := broker.New(broker.Config{Log: log}, indexCard(0), procs.Map{})
	b.Tick(ctx)
	go server.Serve(ctx, ln, node.One(b), server.Extras{}, log)

	notice := &holdNotice{stop: cancel}
	code := Run(Env{Args: []string{"hold", "--socket", sock, "--for", "250ms"},
		Out: io.Discard, Err: notice, Version: "test"})
	msg := notice.text.String()
	if code != ExitSystem || !strings.Contains(msg, "held as hold-1") ||
		!strings.Contains(msg, "lost lease hold-1") || strings.Contains(msg, "hold released") {
		t.Fatalf("hold after daemon shutdown: exit %d, stderr %q", code, msg)
	}
}

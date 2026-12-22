// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/runs"
)

// The run holds a handle on the engine it took over, and Windows answers the
// start time of an ended process for as long as one is open.
func TestWaitGoneEndsWhileAHandleIsOpen(t *testing.T) {
	cmd := exec.Command("ping", "-n", "30", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	p, err := os.FindProcess(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	r := runs.Record{PID: p.Pid, Start: procs.System{}.StartTime(p.Pid)}
	gone := make(chan error, 1)
	go func() { gone <- waitGone(p, r) }()
	select {
	case err := <-gone:
		t.Fatalf("returned while the engine runs: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	_ = cmd.Process.Kill()
	select {
	case err := <-gone:
		if exitCode(nil, err) == 0 {
			t.Fatalf("a killed engine read as a clean exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waits for an engine that has ended")
	}
}

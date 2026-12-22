// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"os/exec"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/runs"
)

// A parent that never reaps (a supervisor as PID 1 of a container) leaves an
// ended engine in the process table with its start time.
func TestWaitGoneEndsOnAnUnreapedEngine(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	r := runs.Record{PID: cmd.Process.Pid, Start: procs.System{}.StartTime(cmd.Process.Pid)}
	gone := make(chan struct{})
	go func() { _ = waitGone(nil, r); close(gone) }()
	select {
	case <-gone:
		t.Fatal("returned while the engine runs")
	case <-time.After(300 * time.Millisecond):
	}
	_ = cmd.Process.Kill() // and nobody waits for it
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("still waits for an engine that has ended")
	}
}

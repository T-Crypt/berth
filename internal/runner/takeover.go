// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runs"
	"github.com/T-Crypt/berth/internal/server"
)

// An engine outlives a berth run that is killed: it keeps the card, and
// nothing is left to drain it. The next berth run of the same command would
// wait on that engine forever (#300), and a second copy could not bind its
// port. So that run takes the engine over: it asks berthd for the lease of
// the running PID and stands in for the berth run that is gone.

// commandID identifies what a run starts: the command, the directory it runs
// in, the card and the slice. Two runs with the same ID start the same
// engine. It is "" for a run that holds state a later run cannot know (a
// park, a front port, an open lend, a container, a training), so nothing
// takes that engine over.
func commandID(o Options) string {
	if o.Front != "" || o.Checkpoint || o.Park != nil || o.Hook || o.Lend != nil ||
		o.Container != "" || o.Compose != "" || o.Training || o.Exclusive || len(o.Argv) == 0 {
		return ""
	}
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(append([]string{wd, o.Card, o.Slice}, o.Argv...), "\x00")))
	return hex.EncodeToString(sum[:])
}

// leftEngine is the record of a running engine this command started under a
// berth run that is gone, and whether there is one.
func leftEngine(o Options) (runs.Record, bool) {
	id := commandID(o)
	if id == "" {
		return runs.Record{}, false
	}
	start := procs.System{}.StartTime
	for _, r := range runs.List(runs.Dir(o.Socket), start) {
		if r.Engine == o.Engine && r.Command == id && r.Reason != runs.ReasonKeepUp &&
			r.WrapperState(start) == "exited" && !procs.Exited(r.PID) {
			return r, true
		}
	}
	return runs.Record{}, false
}

// takeOver leases the card to an engine leftEngine found. berthd decides:
// it checks the PID and start time, and gives one PID one lease, so of two
// runs that ask, one gets it. A refusal for now is asked again: the engine
// runs, so asking for the card the usual way would start a second copy. A nil
// cmd means that there is nothing to take over any more; ok is false when
// this run has waited as long as it may.
func takeOver(o Options, r runs.Record, say func(string, ...any)) (cmd *exec.Cmd, conn *proto.Conn, raw net.Conn, ok bool) {
	// The handle comes first and the start time is read again after it, so
	// the handle cannot be for a later process with the same PID.
	p, err := os.FindProcess(r.PID)
	if err != nil || (procs.System{}).StartTime(r.PID) != r.Start {
		return nil, nil, nil, true
	}
	var deadline time.Time
	if o.Wait > 0 {
		deadline = time.Now().Add(o.Wait)
	}
	said := ""
	for {
		m, conn, raw, err := askTakeover(o, r)
		switch {
		case err == nil && m.Op == proto.OpGranted:
			say("took over %s (pid %d) as %s: its berth run is gone, the engine kept running", o.Engine, r.PID, m.Lease)
			return &exec.Cmd{Process: p}, conn, raw, true
		case err == nil && !m.Retry:
			say("%s already runs as pid %d without its berth run, and berthd will not lease it (%s); asking for the card", o.Engine, r.PID, m.Reason)
			return nil, nil, nil, true
		case err != nil:
			m.Reason = err.Error()
		}
		if m.Reason != said {
			said = m.Reason
			say("%s already runs as pid %d without its berth run and has no lease yet (%s); asking again", o.Engine, r.PID, m.Reason)
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			say("refused: gave up after %s; %s (pid %d) keeps running without a lease", o.Wait, o.Engine, r.PID)
			return nil, nil, nil, false
		}
		time.Sleep(o.pollEvery())
		if procs.Exited(r.PID) || (procs.System{}).StartTime(r.PID) != r.Start {
			return nil, nil, nil, true
		}
	}
}

// askTakeover asks berthd once. The connection is open only on a grant.
func askTakeover(o Options, r runs.Record) (proto.Msg, *proto.Conn, net.Conn, error) {
	conn, raw, err := server.Dial(o.Socket)
	if err != nil {
		return proto.Msg{}, nil, nil, err
	}
	var m proto.Msg
	if err = conn.Send(reattachMsg(o, r.PID, r.Start, &containerRef{}, false, newLine(nil))); err == nil {
		m, err = conn.Recv()
	}
	if err != nil || m.Op != proto.OpGranted {
		raw.Close()
	}
	return m, conn, raw, err
}

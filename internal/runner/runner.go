// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

// Package runner is `berth run`: acquire a berth, start the engine, hand
// the berth back by stopping the engine when berthd asks, and exit with the
// engine's status. If berthd is down the engine runs anyway (fail-open), so
// Berth never becomes the reason a model cannot load.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/T-Crypt/berth/internal/comfy"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/engines"
	"github.com/T-Crypt/berth/internal/front"
	"github.com/T-Crypt/berth/internal/httpauth"
	"github.com/T-Crypt/berth/internal/lend"
	"github.com/T-Crypt/berth/internal/park"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runs"
	"github.com/T-Crypt/berth/internal/server"
)

type Options struct {
	Socket string
	Engine string
	// Card is the card the run asked for (berth run --gpu, the entry's
	// gpu): its name on the node or its PCI address, or a comma list of
	// them for one lease on several cards. "" = the first card,
	// and the engine's environment is left as it is.
	Card     string
	Group    string // the engine family for juggles and usage (llama-swap's models: "llama-swap")
	Priority string
	// Needs is the card memory in bytes, one value per card in Card's
	// order; one value sizes every card, none takes the whole card.
	Needs []uint64
	// LearnSize: with no Needs, berthd sizes the lease from the most this
	// engine has been measured holding, not the whole card.
	LearnSize bool
	Pinned    bool // never drained: an app that must not be stopped (Blender, a capture)
	Training  bool // berth train: a pinned hold that locks its cards; berthd refuses every other request there
	// Exclusive: berth train --exclusive puts the granted cards in the
	// driver's exclusive-process compute mode for the run's life, so no
	// program outside Berth can open them either.
	Exclusive  bool
	StampGrant bool // include the grant time in the gateway log
	Switched   bool // a person's switch (the wake page's Launch, /v1/berth/switch): wins a juggle
	// MinTurn is a minimum turn: while the lease is younger than it after
	// the grant, no request of equal or lower priority drains it, and
	// neither does a higher one; only a hold (a game, a call, berth hold)
	// takes the card out. When the turn ends the normal rules apply; a
	// re-attach starts a fresh turn. 0 = off.
	MinTurn time.Duration
	// ParkTTL is how long the lease may stay parked before the broker stops
	// the engine, in place of the node's [park] ttl. 0 = the node's.
	ParkTTL time.Duration
	// Window holds the lease to set hours: berthd grants it inside them and
	// asks the card back when they close, at the drain's boundary. Zero = no
	// window.
	Window    proto.Window
	Wait      time.Duration
	DrainPost string // asked first on drain, e.g. llama-swap's unload URL
	// DrainSlots is an engine base URL with a llama.cpp-style /slots: on
	// drain, wait until no slot is processing, then post DrainPost or stop
	// the engine, so a drain never cuts off the request it is serving. For
	// a server with no unload URL (Strata), and for a llama-swap model,
	// whose slots are under /upstream/<model>, not at DrainPost's origin.
	// Without it, DrainPost's origin is the base.
	DrainSlots string
	// DrainComfyUI is a ComfyUI base URL: on drain, wait until its queue
	// has nothing running or pending before any stop step, so a job is
	// never cut off. There is no time limit; a job ends when it ends.
	DrainComfyUI string
	// yielded reports a yield from inside the running ComfyUI job, which a
	// drain's boundary wait counts as the job's end. drain sets it.
	yielded func() bool
	// drainRefused tells the daemon a drain stopped at a boundary this
	// run could not prove safe, so the lease goes back to active instead
	// of staying draining. drain sets it; nil in tests.
	drainRefused func(string)
	// Session release is opt-in and uses the same drain ticket as daemon requests.
	ExitComfyUIIdle      bool
	ExitComfyUIIdleAfter time.Duration
	// APIKeyEnv names the credential source; APIKey is resolved once by Run.
	APIKeyEnv  string
	APIKeyFile string
	APIKey     string
	// DrainMax is a ceiling on how long a drain may wait at a boundary (a
	// processing slot, a running ComfyUI job) before it runs the normal
	// stop ladder anyway: a wedged engine that keeps reporting busy holds
	// the card without it. 0 = unbounded, the default, so a long
	// generation is never cut off. A drain for a strictly higher-priority
	// waiter also carries the broker's [priority] preempt_after ceiling;
	// the shorter of the two ends the wait (see preempt).
	DrainMax time.Duration
	// preempt is the broker's ceiling on this drain, set from OpDrain's
	// MaxWaitS only when a strictly higher-priority waiter preempts this
	// holder. 0 = none. preemptFor is the waiter's reason, used in the
	// line that says the ceiling ended the wait.
	preempt    time.Duration
	preemptFor string
	// ceiling is the drain's ceiling shared with its running boundary: a
	// later OpDrain for a higher-priority waiter tightens it in place, so
	// the boundary and the front read the new limit from the start of
	// their wait. nil means one built from preempt.
	ceiling *drainCeiling
	// KV snapshots (config kv_snapshots). On a drain, after the slot
	// boundary and before the park step or anything stops the engine, the
	// runner saves every idle slot's prompt cache into KVDir through the
	// engine's own slot actions and asks the engine to trim nothing: the
	// runner itself removes the least recently saved snapshots past
	// KVBudget. Empty KVDir or KVBase disables the whole step.
	KVDir string
	// KVBudget is the snapshot directory's budget in bytes.
	KVBudget int64
	// KVBase is the engine base the slot calls go to: the entry's
	// drain_slots, else the origin of its drain_post, else the engine URL.
	KVBase string
	// KVFloor is the [library] free_floor fraction the save guard keeps on
	// the snapshot directory's root; 0 turns the guard off.
	KVFloor float64
	// Park, when set, is the engine's park adapter: on a drain, after the
	// boundary and before the stop ladder, the runner asks the broker to
	// admit the lease into RAM parking and the adapter moves the weights
	// out of VRAM. A refusal or a failed call falls back to the stop
	// ladder. The engine entry builds it from park = "hook".
	Park *park.Adapter
	// ParkBase is the base URL the park adapter and the resume probe go
	// to.
	ParkBase string
	// ParkProbe is the path the engine answers once its card memory is
	// back after a resume (/v1/models for LLMs, /system_stats for Comfy).
	ParkProbe string
	// Hook marks park = "hook" when the entry gave no adapter: the first
	// drain probes Berth's own park protocol once.
	Hook bool
	// Front is the address of the run's front (berth run --front): the
	// engine's only door, which holds requests while the engine sleeps.
	// The engine listens on a port the run picks, written into its
	// command at PortPlaceholder.
	Front string
	// Checkpoint parks the engine with cuda-checkpoint (park =
	// "checkpoint"): its device memory moves into its own RAM and back.
	// It needs Front, so no request reaches the engine while it sleeps.
	Checkpoint bool
	// Lend is the engine's lend calls, built from its entry's lend = "hook"
	// (internal/lend). The run declares the capability to berthd, and only a
	// run that declares it is ever asked to give part of the card to a waiter
	// or to take it back.
	Lend *lend.Adapter
	// WholeMachine is the entry's whole_machine: berthd stops what this
	// run drains rather than parking it, and grants nothing parked beside it.
	WholeMachine bool
	// front is the open front, set by Run.
	front *front.Front
	// Container is the one container the engine runs in (berth run
	// --container NAME, the name of `docker run --name`).
	Container string
	// Compose is the Compose file the engine's project runs from (berth run
	// --compose PATH): its containers are the engine, and the drain stops
	// the project through the runtime CLI instead of signalling this
	// process group, because containerd-shim, not this wrapper, parents the
	// engine. The containers are Berth's because this command started them;
	// nothing else is ever stopped. Container and Compose are mutually
	// exclusive, and config.Validate keeps them so.
	Compose string
	// Slice is the systemd slice (NAME.slice) the engine's scope is
	// created under (berth run --slice, the entry's slice): the slice
	// unit carries resource policy, CPU, memory and swap limits, so the
	// engine and everything it forks inherit them. Linux user manager
	// only; elsewhere the engine runs where the run leaves it.
	Slice string
	// CLI is the runtime CLI exec: every docker or podman inspect, list and
	// stop runs through it, under the timeout the caller names, and it
	// returns the command's combined output; nil = the real CLI, tests fake
	// it and assert the argv.
	CLI func(argv []string, timeout time.Duration) (string, error)
	// container carries the resolved containers (the runtime that answered
	// and the full IDs) from the resolver goroutine to the drain; Run sets
	// it, tests that fake the resolution set it directly.
	container  *containerRef
	Grace      time.Duration // per drain step before escalating
	FailClosed bool          // refuse to start when berthd is unreachable
	Retry      time.Duration // how often a run that lost berthd dials it again; 0 = 2s
	Argv       []string
	Stderr     io.Writer
	// Output, when set, gets a copy of the engine's own stdout and stderr
	// (the terminal still gets them too). The gateway keeps its tail, so a
	// start that dies says why in the engine's words, not berth's.
	Output io.Writer
	// Log is the run's debug log (nil = silent). It records the one
	// product decision the run makes without asking: whether the engine
	// child starts in its own systemd scope.
	Log *slog.Logger
}

// ExitRefused is EX_TEMPFAIL: no berth was granted.
const ExitRefused = 75

// pollEvery is how often a background poll retries: the configured Retry,
// or 2s when unset.
func (o Options) pollEvery() time.Duration {
	if o.Retry <= 0 {
		return 2 * time.Second
	}
	return o.Retry
}

// refuseDrain tells the daemon this run could not prove a boundary safe,
// so the lease goes back to active instead of staying draining.
func (o Options) refuseDrain(why string) {
	if o.drainRefused != nil {
		o.drainRefused(why)
	}
}

func Run(o Options) int {
	say := func(format string, a ...any) { fmt.Fprintf(o.Stderr, "berth: "+format+"\n", a...) }
	if o.APIKeyEnv != "" || o.APIKeyFile != "" {
		key, err := (config.Engine{APIKeyEnv: o.APIKeyEnv, APIKeyFile: o.APIKeyFile}).APIKey()
		if err != nil {
			say("credential: %v; not starting %s", err, o.Engine)
			return ExitRefused
		}
		o.APIKey = key
	}

	if o.Front != "" {
		var stop func()
		var err error
		if o, stop, err = openFront(o); err != nil {
			say("%v; not starting %s", err, o.Engine)
			return ExitRefused
		}
		defer stop()
	}

	conn, raw, err := server.Dial(o.Socket)
	if err != nil {
		if o.FailClosed {
			say("berthd unreachable (%v); not starting %s", err, o.Engine)
			return ExitRefused
		}
		// A training that lost berthd still owns the card: nothing starts
		// beside it unprotected.
		if t, ok := runs.Training(runs.Dir(o.Socket), procs.System{}.StartTime); ok {
			say("berthd unreachable (%v) and %s is training on this node; not starting %s", err, t.Engine, o.Engine)
			return ExitRefused
		}
		// The engine starts unleased and the line below dials on, so a
		// daemon that comes up later (berthd starting beside this service
		// at boot) re-attaches it the way it would a run it lost.
		say("UNPROTECTED: berthd unreachable (%v); starting %s without a lease, retrying", err, o.Engine)
		conn, raw = nil, nil
	}

	if o.CLI == nil {
		o.CLI = execCLI
	}
	var cardEnv string
	var cmd *exec.Cmd
	left, taken := runs.Record{}, false
	if conn != nil {
		if r, ok := leftEngine(o); ok {
			c, cn, rw, ok := takeOver(o, r, say)
			if !ok {
				raw.Close()
				return ExitRefused
			}
			if c != nil {
				raw.Close()
				cmd, conn, raw, left, taken = c, cn, rw, r, true
			}
		}
		defer raw.Close()
	}
	if conn != nil && !taken {
		granted, ok := acquire(o, conn, say)
		if !ok {
			return ExitRefused
		}
		cardEnv = visibleDevices(o.Card, granted, os.LookupEnv, say)
		if o.Exclusive {
			restore, err := exclusive(o, granted.CardUUID)
			if err != nil {
				say("--exclusive: %v; not starting %s", err, o.Engine)
				return ExitRefused
			}
			defer restore(say)
		}
	}

	session := comfySession{granted: time.Now()}
	if !taken {
		cmd = command(o, o.Output)
		if cardEnv != "" {
			cmd.Env = append(os.Environ(), cardEnv)
		}
		session.granted = time.Now()
		if err := cmd.Start(); err != nil {
			say("start %s: %v", o.Argv[0], err)
			return 127
		}
	}
	afterStart(cmd)

	// The record covers the whole life of the engine, not only the hours no
	// daemon answers. berthd reads these records before it grants anything,
	// so an engine still on the card keeps the card even when its run has not
	// yet noticed the lost socket: the record is the only witness to it
	// (#354). reason is "" while a lease holds.
	started := time.Now()
	childStart := procs.System{}.StartTime(cmd.Process.Pid)
	if taken {
		started, childStart = left.Started, left.Start
	}
	command := commandID(o)
	self, selfStart := os.Getpid(), procs.System{}.StartTime(os.Getpid())
	dir := runs.Dir(o.Socket)
	writeRecord := func(reason string) {
		_, err := runs.Write(dir, runs.Record{
			Engine: o.Engine, PID: cmd.Process.Pid, Start: childStart, Started: started,
			Reason: reason, Wrapper: self, WrapperStart: selfStart, Training: o.Training, Command: command,
		})
		if err != nil {
			fmt.Fprintf(o.Stderr, "berth: could not record the run: %v\n", err)
		}
	}
	if conn == nil {
		writeRecord(runs.ReasonStart)
	} else {
		writeRecord("")
	}
	defer runs.Remove(dir, cmd.Process.Pid)

	done := make(chan struct{})

	var cid containerRef
	o.container = &cid

	// line is the lease's live conn and park state; the drain, the resume
	// and the container resolver ride it across reattach loops.
	line := newLine(conn)
	if conn != nil {
		line.startTurn()
	}
	// A stop signal is forwarded from the moment the engine runs, and the
	// attach that makes the lease stoppable goes out only once the handler
	// is installed: a stop can never reach an attached lease the wrapper
	// does not yet answer.
	signalsReady := make(chan struct{})
	go forwardSignals(cmd, done, func() bool { return o.Checkpoint && line.isParked() }, line.askStop, signalsReady)
	<-signalsReady
	if conn != nil {
		_ = conn.Send(proto.Msg{Op: proto.OpAttach, PID: cmd.Process.Pid})
	}
	if o.Checkpoint {
		o.Park = checkpointPark(o, cmd.Process.Pid, say)
	}

	// A container engine resolves its containers to their full IDs and names
	// them on the lease, so the broker attributes the engine's GPU processes
	// (containerd-shim parents them, not this wrapper). The IDs also ride on
	// any re-attach, in case the daemon changes before the next poll.
	if o.Container != "" || o.Compose != "" {
		go resolveContainers(o, line, cmd, done, &cid, say)
	}

	// One drain at a time: a drain parks the engine or stops it, and the
	// daemon's next drain waits for that answer. A token leaves the slot
	// without a drain under way and comes back when it ends.
	drainTicket := make(chan struct{}, 1)
	drainTicket <- struct{}{}
	// A drain that arrives while one runs with a ceiling tightens the
	// running one in place: it does not start a second drain, and the
	// boundary, the front and the stop ladder all read the new ceiling.
	// A drain without a ceiling is kept, the newest only, and runs when
	// the current one ends: a drain that parked the engine must still hear
	// "berth stop" or "park did not free the card" sent during its park
	// call.
	var pendingMu sync.Mutex
	var pending *queuedDrain
	var running *drainCeiling
	startDrain := func(opts Options, reason string, maxWait time.Duration) {
		ceiling := newDrainCeiling(maxWait, reason)
		select {
		case <-drainTicket:
		default:
			pendingMu.Lock()
			if maxWait > 0 && running != nil {
				running.tighten(maxWait, reason)
				pendingMu.Unlock()
				return
			}
			pending = &queuedDrain{opts, reason, maxWait}
			pendingMu.Unlock()
			return
		}
		pendingMu.Lock()
		running = ceiling
		pendingMu.Unlock()
		go func() {
			defer func() { drainTicket <- struct{}{} }()
			for next := (&queuedDrain{opts, reason, maxWait}); next != nil; {
				next.opts.preempt = next.maxWait
				next.opts.ceiling = ceiling
				drain(next.opts, cmd, line, done, next.reason, say)
				pendingMu.Lock()
				next, pending = pending, nil
				running = nil
				if next != nil {
					ceiling = newDrainCeiling(next.maxWait, next.reason)
					running = ceiling
				}
				pendingMu.Unlock()
				select {
				case <-done:
					return
				default:
				}
			}
		}()
	}
	if o.ExitComfyUIIdle {
		go func() {
			complete := false
			for {
				if !complete {
					complete = session.wait(o, done, say)
				}
				if complete {
					opts := o
					// Completing a session ends it rather than parking its idle process.
					opts.Park, opts.Hook = nil, false
					startDrain(opts, "ComfyUI session complete", 0)
				}
				select {
				case <-done:
					return
				case <-time.After(o.pollEvery()):
				}
			}
		}()
	}

	// Every iteration of the re-attach loop rewrites the record: the reason
	// says whether the engine is unleased right now. Run removes it after the
	// listener returns.
	listening := make(chan struct{})
	if raw != nil {
		go func(c net.Conn) { <-done; c.Close() }(raw)
	}
	go func() {
		defer close(listening)
		// A run that found no daemon at its start has no line to hear yet:
		// it goes straight to dialling.
		reason := runs.ReasonStart
		for {
			if conn != nil {
				err := listen(conn, func(m proto.Msg) {
					switch {
					case m.Op == proto.OpDrain:
						startDrain(o, m.Reason, time.Duration(m.MaxWaitS*float64(time.Second)))
					case m.Op == proto.OpParkOK || m.Op == proto.OpRefused:
						line.note(m)
					case m.Op == proto.OpLend:
						go line.lendStep(o, m, say)
					case m.Op == proto.OpReturn:
						go line.returnStep(o, m.LendID, say)
					case m.Op == proto.OpGranted && m.Resume:
						line.startTurn()
						if waking, ok := line.beginWake(); ok {
							go line.resume(o, cmd, done, waking, say)
						}
					case m.Op == proto.OpYield:
						line.setYield(time.Duration(m.Yield * float64(time.Second)))
						if m.Yield > 0 {
							say("%s yielded the card from inside its job for %s", o.Engine, time.Duration(m.Yield*float64(time.Second)))
						} else {
							say("%s ended its yield", o.Engine)
						}
					}
				})
				select {
				case <-done:
					return
				default:
				}
				// The engine keeps running (fail-open) and is on record as
				// unprotected until a daemon answers again and re-attaches it.
				say("UNPROTECTED: lost berthd (%v); %s keeps running without a lease, retrying", err, o.Engine)
				reason = runs.ReasonLost
			}
			writeRecord(reason)
			line.adoptLends(o, say)
			var lease string
			conn, raw, lease = reattach(o, cmd, done, &cid, line)
			if conn == nil {
				return
			}
			// Hang up when the engine exits, as the first connection does,
			// so the daemon frees the lease even if this process lives on.
			go func(c net.Conn) { <-done; c.Close() }(raw)
			line.setConn(conn)
			if ids := cid.list(); len(ids) > 0 {
				_ = conn.Send(proto.Msg{Op: proto.OpAttach, PID: cmd.Process.Pid, Containers: ids})
			}
			writeRecord("")
			say("re-attached %s as %s", o.Engine, lease)
		}
	}()

	if taken {
		err = waitGone(cmd.Process, left)
	} else {
		err = cmd.Wait()
	}
	afterWait(cmd)
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // exited cleanly; a grandchild still held the output copy
	}
	code := exitCode(cmd, err)
	if taken && line.stopWasAsked() {
		code = 0 // this run ended it on purpose
	}
	if code == 0 || line.stopWasAsked() || stopSignal(code) {
		_ = line.send(proto.Msg{Op: proto.OpFinished})
	}
	close(done)
	<-listening
	return code
}

// acquire asks berthd for the card and waits for the grant. It returns the
// device entry the engine starts with, and false when there is no grant.
func acquire(o Options, conn *proto.Conn, say func(string, ...any)) (proto.Msg, bool) {
	if err := conn.Send(proto.Msg{Op: proto.OpAcquire, Card: o.Card, Engine: o.Engine, Group: o.Group, Priority: o.Priority, Needs: largest(o.Needs), NeedsEach: each(o.Needs), LearnSize: o.LearnSize, Wait: o.Wait.Seconds(), Pinned: o.Pinned, Training: o.Training, Switched: o.Switched, Lend: o.Lend != nil, WholeMachine: o.WholeMachine, MinTurn: o.MinTurn.Seconds(), ParkTTL: o.ParkTTL.Seconds(), Window: o.Window.String()}); err != nil {
		say("acquire: %v", err)
		return proto.Msg{}, false
	}
	for {
		m, err := conn.Recv()
		if err != nil {
			say("berthd went away while %s was waiting: %v", o.Engine, err)
			return proto.Msg{}, false
		}
		switch m.Op {
		case proto.OpWaiting:
			say("waiting: %s", m.Reason)
		case proto.OpRefused:
			say("refused: %s", m.Reason)
			return proto.Msg{}, false
		case proto.OpGranted:
			grant := m.Lease
			if o.StampGrant {
				grant += ", at " + time.Now().UTC().Format(time.RFC3339Nano)
			}
			if m.Reason != "" {
				say("granted %s, WARNING: %s", grant, m.Reason)
			} else {
				say("granted %s", grant)
			}
			return m, true
		}
	}
}

// listen hears the daemon until the connection drops, passing each
// message to the runner's router, and returns why it dropped.
func listen(conn *proto.Conn, onMsg func(proto.Msg)) error {
	for {
		m, err := conn.Recv()
		if err != nil {
			return err
		}
		onMsg(m)
	}
}

// reattach dials berthd every Retry until one leases the running engine the
// card again, or the engine exits. A refusal marked Retry holds only for now
// (the card does not show a never-leased engine yet), so the run asks again.
// Any other refusal (an older daemon that does not know reattach, or a PID
// that is no longer this engine) ends the attempts: the engine stays on
// record as unprotected until it exits. The
// line carries what the engine is in the middle of: parked weights, and the
// one lend still open if the run holds one.
func reattach(o Options, cmd *exec.Cmd, done <-chan struct{}, cid *containerRef, line *leaseLine) (*proto.Conn, net.Conn, string) {
	every := o.pollEvery()
	pid := cmd.Process.Pid
	start := procs.System{}.StartTime(pid)
	parked := line.isParked()
	said := ""
	for {
		select {
		case <-done:
			return nil, nil, ""
		case <-time.After(every):
		}
		conn, raw, err := server.Dial(o.Socket)
		if err != nil {
			continue
		}
		err = conn.Send(reattachMsg(o, pid, start, cid, parked, line))
		var m proto.Msg
		if err == nil {
			m, err = conn.Recv()
		}
		switch {
		case err != nil:
			raw.Close()
		case m.Op == proto.OpGranted:
			return conn, raw, m.Lease
		case m.Retry:
			raw.Close()
			if m.Reason != said {
				said = m.Reason
				fmt.Fprintf(o.Stderr, "berth: %s has no lease yet (%s); asking again\n", o.Engine, m.Reason)
			}
		default:
			raw.Close()
			fmt.Fprintf(o.Stderr, "berth: berthd would not re-attach %s (%s); it stays unprotected\n", o.Engine, m.Reason)
			<-done
			return nil, nil, ""
		}
	}
}

// reattachMsg is what a re-attach tells the new daemon: the lease as it was,
// plus what the engine is in the middle of. A lend the run holds open is
// named by ticket with the bytes the engine gave, so the new daemon restores
// the holder as `lent` instead of counting its full budget and blocking
// waiters behind memory that is already gone.
func reattachMsg(o Options, pid int, start uint64, cid *containerRef, parked bool, line *leaseLine) proto.Msg {
	m := proto.Msg{Op: proto.OpReattach, Card: o.Card, Engine: o.Engine, Group: o.Group, Priority: o.Priority,
		Needs: largest(o.Needs), NeedsEach: each(o.Needs), LearnSize: o.LearnSize, Pinned: o.Pinned, Training: o.Training, Lend: o.Lend != nil, WholeMachine: o.WholeMachine,
		MinTurn: o.MinTurn.Seconds(), Held: line.held().Seconds(), ParkTTL: o.ParkTTL.Seconds(), Window: o.Window.String(),
		PID: pid, PIDStart: start, Containers: cid.list(), Parked: parked}
	if t, ok := line.openLend(); ok {
		m.LendID, m.Lent = t.ID, t.MiB<<20
	}
	return m
}

// jobBoundary waits for ComfyUI's queue to empty. It reports false when
// the engine exited meanwhile, true at the boundary. An unreadable queue
// (ComfyUI still starting, or wedged) is reported and waited out the same
// way: Berth has no proof a job is not running. A DrainMax ends the wait
// and the drain goes on to the stop ladder.
func jobBoundary(o Options, done <-chan struct{}, say func(string, ...any)) bool {
	var session comfySession
	return session.wait(o, done, say)
}

// drainProgressEvery is how often a drain boundary that is still busy
// says so, so the journal shows why the drain is taking.
var drainProgressEvery = 60 * time.Second

// drainCeiling is a drain's boundary ceiling, shared by the drain that
// started it, the boundary waits it runs, and a later OpDrain that
// tightens it. max 0 means no ceiling; why names the waiter for the line
// that says the ceiling ended the wait. changed is closed on every
// tighten, so a front's Sleep wakes and reads the new limit.
type drainCeiling struct {
	mu      sync.Mutex
	max     time.Duration
	why     string
	changed chan struct{}
}

func newDrainCeiling(max time.Duration, why string) *drainCeiling {
	return &drainCeiling{max: max, why: why, changed: make(chan struct{})}
}

// tighten lowers the ceiling. A ceiling that is absent or already tighter
// is left alone.
func (c *drainCeiling) tighten(max time.Duration, why string) {
	if max <= 0 {
		return
	}
	c.mu.Lock()
	if c.max > 0 && c.max <= max {
		c.mu.Unlock()
		return
	}
	c.max, c.why = max, why
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

func (c *drainCeiling) get() (time.Duration, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.max, c.why
}

// Changed is closed when the ceiling tightens.
func (c *drainCeiling) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// Limit is the ceiling, 0 for none; it satisfies front.Ceiling.
func (c *drainCeiling) Limit() time.Duration {
	max, _ := c.get()
	return max
}

// boundaryWait tracks a drain boundary that has to wait (a processing
// slot, a running ComfyUI job, an unreadable queue): when the wait
// started and what its reads showed. It says so once a minute and ends
// the wait when a max has elapsed.
type boundaryWait struct {
	refuse   bool
	engine   string
	max      time.Duration // drain_max; 0 = wait as long as it takes
	ceiling  *drainCeiling // the broker's ceiling, read again on every tick; nil = none
	because  string        // the ceiling's waiter, when none is given at the call
	start    time.Time     // zero until the first note
	last     time.Time     // when the last progress line was printed
	progress string        // what the last read showed, in a progress line
	stop     string        // ...and in the line that ends the wait
}

// waitMax is the shorter of drain_max and the ceiling, read at the time it
// is called so a ceiling that tightened during the wait applies from the
// wait's start. why is the ceiling's waiter, empty for a drain_max end.
func (w *boundaryWait) waitMax() (time.Duration, string, bool) {
	return boundaryMax(w.max, w.ceiling, w.because)
}

// boundaryMax is the shorter of a drain's own max and its shared ceiling.
// ok is false when neither bounds the wait.
func boundaryMax(max time.Duration, ceiling *drainCeiling, because string) (time.Duration, string, bool) {
	why := ""
	if ceiling != nil {
		if m, y := ceiling.get(); m > 0 && (max <= 0 || m < max) {
			max, why = m, y
		}
	}
	if max <= 0 {
		return 0, "", false
	}
	if why == "" {
		why = because
	}
	return max, why, true
}

// note remembers what the boundary shows and starts the wait clock on
// the first note.
func (w *boundaryWait) note(progress, stop string) {
	if w.start.IsZero() {
		w.start = time.Now()
		w.last = w.start
	}
	w.progress, w.stop = progress, stop
}

// tick says why the drain is still waiting, once a minute, and says the
// wait is over when the max has elapsed; it returns true then, and the
// drain continues as for an idle engine.
func (w *boundaryWait) tick(say func(string, ...any)) bool {
	if w.start.IsZero() {
		return false
	}
	if max, why, ok := w.waitMax(); ok && time.Since(w.start) >= max {
		switch {
		case w.refuse:
			say("drain refused: %s still busy after %s (%s); keeps its lease", w.engine, max, w.stop)
		case why != "":
			say("%s still busy after %s (%s); draining anyway for %s", w.engine, max, w.stop, why)
		default:
			say("%s still busy after %s (%s); draining anyway", w.engine, max, w.stop)
		}
		return true
	}
	if time.Since(w.last) >= drainProgressEvery {
		say("draining %s: %s for %s", w.engine, w.progress, time.Since(w.start).Round(time.Second))
		w.last = time.Now()
	}
	return false
}

// slotSummary names how many slots a read showed busy, in the words a
// drain line uses: "1 slot busy", "3 slots processing".
func slotSummary(n int, state string) string {
	if n == 1 {
		return "1 slot " + state
	}
	return fmt.Sprintf("%d slots %s", n, state)
}

// slotBoundaryAt waits until the engine at base reports no processing
// slot, so an unload never cuts an in-flight request off. A host with no
// boundary at all (404, a body that is not a slot list) unloads at once
// and says so, as does an unreachable host when the run is not
// fail-closed. A fail-closed run waits for a connection that is refused
// or not there yet, and refuses for a boundary that answers but cannot be
// read. A sick boundary (any other status, a read timeout) waits like a
// busy one: Berth then has proof work was running and none that it
// stopped. An engine that exits meanwhile ends the drain. A DrainMax ends
// it too: after that long the drain goes on to the stop ladder, so a wedged
// engine that keeps reporting busy holds the card no longer.
func slotBoundaryAt(o Options, base string, done <-chan struct{}, say func(string, ...any)) bool {
	if base == "" {
		return true
	}
	every := o.pollEvery()
	url := base + "/slots"
	max := o.DrainMax
	if max == 0 && o.FailClosed {
		max = 4 * o.Grace
		if max <= 0 {
			max = 2 * time.Minute
		}
	}
	wait := &boundaryWait{engine: o.Engine, max: max, refuse: o.FailClosed, ceiling: o.ceiling, because: o.preemptFor}
	n, err := slotsBusy(url, o.APIKey)
	if err != nil {
		switch {
		case o.FailClosed && slotsUnreachable(err):
			// A connection that is refused or not there yet is not proof
			// the engine has no boundary: an engine that is still starting
			// looks the same. Wait for it to answer.
			say("drain: slot boundary not reachable yet (%v); waiting for it to answer", err)
			wait.note("boundary unreachable", "boundary unreachable")
		case o.FailClosed && failOpen(err):
			o.refuseDrain(fmt.Sprintf("no readable slot boundary (%v)", err))
			say("drain refused: no readable slot boundary; %s keeps its lease", o.Engine)
			return false
		case failOpen(err):
			say("drain: no slot boundary at %s (%v); unloading anyway", url, err)
			return true
		default:
			say("drain: slot boundary unreadable (%v); waiting for it to answer", err)
			wait.note("boundary unreadable", "boundary unreadable")
		}
	} else if n == 0 {
		return true
	} else {
		say("waiting for the engine to finish its requests before unloading")
		wait.note(slotSummary(n, "busy"), slotSummary(n, "processing"))
	}
	for {
		select {
		case <-done:
			return false
		case <-time.After(every):
		}
		n, err := slotsBusy(url, o.APIKey)
		switch {
		case err != nil && o.FailClosed && slotsUnreachable(err):
			say("drain: the slot boundary is not reachable yet (%v); waiting", err)
			wait.note("boundary unreachable", "boundary unreachable")
		case err != nil && o.FailClosed && failOpen(err):
			o.refuseDrain(fmt.Sprintf("the slot boundary vanished (%v)", err))
			say("drain refused: the slot boundary vanished; %s keeps its lease", o.Engine)
			return false
		case err != nil:
			say("drain: lost the slot boundary (%v); waiting", err)
			wait.note("boundary unreadable", "boundary unreadable")
		case n == 0:
			say("engine idle; unloading")
			return true
		default:
			wait.note(slotSummary(n, "busy"), slotSummary(n, "processing"))
		}
		if wait.tick(say) {
			if o.FailClosed {
				o.refuseDrain("still busy after the drain wait")
			}
			return !o.FailClosed
		}
	}
}

// drainPostBase is the scheme://host the drain-post URL lives on, where its
// /slots boundary would answer; empty when the URL has no usable origin.
func drainPostBase(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// slotsErr carries enough of a failed /slots read for slotBoundary to
// tell "no boundary here" from "boundary sick". A status means the host
// answered; badBody means the body arrived but is not a slot list;
// timeout means the read hit its deadline without an answer. A status of
// 0 with neither flag means no HTTP answer arrived at all.
type slotsErr struct {
	status  int // HTTP status, 0 when no response arrived
	badBody bool
	timeout bool
	err     error
}

func (e *slotsErr) Error() string { return e.err.Error() }

// failOpen reports whether a /slots failure means no boundary exists, so
// the drain may unload at once. 404, an unreachable host, or a body that
// is not a slot list fail open; any other status or a timeout waits.
func failOpen(err error) bool {
	var se *slotsErr
	if !errors.As(err, &se) {
		return false
	}
	if se.badBody {
		return true
	}
	if se.status == http.StatusNotFound {
		return true
	}
	if se.status != 0 {
		return false
	}
	return !se.timeout
}

func slotsTimeout(err error) bool {
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded)
}

// slotsUnreachable reports a read that got no HTTP answer and was not cut
// by its own deadline: a refused, reset or dropped connection. An engine
// that is still starting looks the same, so its boundary may yet answer.
func slotsUnreachable(err error) bool {
	var se *slotsErr
	if !errors.As(err, &se) {
		return false
	}
	return se.status == 0 && !se.timeout && !se.badBody
}

// slotsReadTimeout bounds one /slots read. A var so a test can shorten it.
var slotsReadTimeout = 5 * time.Second

// slotsBusy counts the llama.cpp-style slots that are processing. The
// counting rule is engines.SlotBusy, the same one the engine reader uses.
// Failures come back as a *slotsErr so the caller can tell "no boundary"
// from "sick boundary" (see failOpen).
func slotsBusy(url, key string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), slotsReadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, &slotsErr{err: err}
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, &slotsErr{timeout: slotsTimeout(err), err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, &slotsErr{status: resp.StatusCode, err: fmt.Errorf("GET /slots: %s", resp.Status)}
	}
	var slots []struct {
		State        string `json:"state"`
		IsProcessing *bool  `json:"is_processing"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&slots); err != nil {
		// A body cut by the read deadline is a timeout, not a body that
		// arrived whole and is not a slot list: the engine may answer
		// the next read.
		if slotsTimeout(err) || ctx.Err() != nil {
			return 0, &slotsErr{timeout: true, err: fmt.Errorf("/slots: %w", err)}
		}
		return 0, &slotsErr{badBody: true, err: fmt.Errorf("/slots: %w", err)}
	}
	if slots == nil {
		return 0, &slotsErr{badBody: true, err: errors.New("/slots: expected an array")}
	}
	n := 0
	for _, s := range slots {
		if s.IsProcessing == nil && s.State != "idle" && s.State != "processing" {
			return 0, &slotsErr{badBody: true, err: errors.New("/slots: missing processing state")}
		}
		if engines.SlotBusy(s.State, s.IsProcessing != nil && *s.IsProcessing) {
			n++
		}
	}
	return n, nil
}

// visibleDevices is the CUDA_VISIBLE_DEVICES=UUID entry that keeps the
// engine on the cards the run named, "" when the run named none, when the
// environment already picks the devices, or when a card has no UUID (an
// AMD card, or one in a VM when berthd started).
func visibleDevices(card string, granted proto.Msg, env func(string) (string, bool), say func(string, ...any)) string {
	if card == "" {
		return ""
	}
	if v, ok := env("CUDA_VISIBLE_DEVICES"); ok {
		say("CUDA_VISIBLE_DEVICES=%s is set; %s keeps it", v, granted.Card)
		return ""
	}
	if granted.CardUUID == "" {
		say("%s has no CUDA UUID; the engine must pick the card itself", granted.Card)
		return ""
	}
	return "CUDA_VISIBLE_DEVICES=" + granted.CardUUID
}

func command(o Options, out io.Writer) *exec.Cmd {
	argv := scopeToChild(o.Engine, o.Slice, o.Argv, o.Log)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if out != nil {
		cmd.Stdout, cmd.Stderr = io.MultiWriter(os.Stdout, out), io.MultiWriter(os.Stderr, out)
		// The copy runs through pipes. A grandchild that keeps them open
		// after the engine exits must not hold Wait, and with it the lease.
		cmd.WaitDelay = 2 * time.Second
	}
	isolate(cmd)
	return cmd
}

// ExitCode is a wrapped command's exit status, 128 plus the signal number
// when it was signalled. berth vfio run exits with its script's code.
func ExitCode(cmd *exec.Cmd, err error) int { return exitCode(cmd, err) }

// forwardSignals passes stop signals (llama-swap stopping a model, Ctrl-C)
// to the engine's whole process group. A checkpointed engine is killed
// instead: its CUDA calls block until a restore, so its own shutdown never
// finishes, and the supervisor kills this wrapper before a grace would end.
// asked records each one as a stop on purpose.
func forwardSignals(cmd *exec.Cmd, done <-chan struct{}, locked func() bool, asked func(), ready chan<- struct{}) {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, stopSignals...)
	defer signal.Stop(ch)
	if ready != nil {
		close(ready)
	}
	for {
		select {
		case <-done:
			return
		case s := <-ch:
			asked()
			if locked() {
				kill(cmd)
				continue
			}
			signalGroup(cmd, s)
		}
	}
}

// drain stops the engine politely, then less so: the ComfyUI unload (models
// out of VRAM once an empty queue proves no job is running), the drain URL
// (llama-swap unloads the model and stops us itself, past its slot
// boundary), then a terminate to the process group, then a kill. Each step
// gets Grace to work.
// queuedDrain is a drain that arrived while another ran.
type queuedDrain struct {
	opts    Options
	reason  string
	maxWait time.Duration
}

// drainWait is how long a drain waits at its boundary: --drain-max, or
// for as long as a request takes when it is unset.
func drainWait(o Options) time.Duration {
	if o.DrainMax > 0 {
		return o.DrainMax
	}
	return time.Duration(math.MaxInt64)
}

func drain(o Options, cmd *exec.Cmd, line *leaseLine, done <-chan struct{}, reason string, say func(string, ...any)) {
	// A higher-priority preempt puts a ceiling on the boundary wait. The
	// shorter of it and drain_max ends the wait; the normal ladder then
	// stops the engine berth run started. A ceiling shared with the run is
	// read at each boundary tick, so one that arrives mid-drain applies
	// from the start of that wait.
	if o.ceiling == nil && o.preempt > 0 {
		o.ceiling = newDrainCeiling(o.preempt, reason)
		o.preemptFor = reason
	}
	o.drainRefused = func(why string) {
		_ = line.send(proto.Msg{Op: proto.OpDrainRefused, Reason: why})
	}
	say("draining %s: %s", o.Engine, reason)
	line.awaitWake(o.Engine, done, say)
	if o.DrainComfyUI != "" {
		boundary := o
		boundary.ExitComfyUIIdle = false
		boundary.yielded = line.yielding
		if !jobBoundary(boundary, done, say) {
			return
		}
		// A park hook does its own unload (with the RAM copy kept); only
		// an engine without one unloads-and-stops here.
		if o.Park == nil && !o.Hook {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := comfy.Free(httpauth.WithBearer(ctx, o.APIKey), o.DrainComfyUI, true)
			cancel()
			if err != nil {
				say("ComfyUI unload (%v); stopping the server instead", err)
			} else {
				say("ComfyUI models unloaded; stopping the server")
			}
		}
	}
	wait := func() bool {
		select {
		case <-done:
			return true
		case <-time.After(o.Grace):
			return false
		}
	}
	switch {
	case o.front != nil:
		// A front is its engine's boundary: it holds new requests and
		// waits for the ones in flight, as long as --drain-max allows. An
		// engine whose request outlived that wait is never parked
		// mid-request (docs/design.md, rule 3): this drain stops it.
		if !o.front.SleepCeiling(drainWait(o), o.ceiling) {
			if max, why, ok := boundaryMax(o.DrainMax, o.ceiling, o.preemptFor); ok && why != "" {
				say("a request to %s outlived the preempt ceiling %s (%s); stopping it instead of parking it", o.Engine, max, why)
			} else if ok {
				say("a request to %s outlived --drain-max %s; stopping it instead of parking it", o.Engine, max)
			} else {
				say("a request to %s outlived the boundary; stopping it instead of parking it", o.Engine)
			}
			o.Park, o.Hook = nil, false
		}
	case o.DrainSlots != "":
		// The base as given: llama-swap serves a model's slots only under
		// /upstream/<model>, beside an unload URL on the same host.
		if !slotBoundaryAt(o, strings.TrimRight(o.DrainSlots, "/"), done, say) {
			return
		}
	case o.DrainPost != "":
		if !slotBoundaryAt(o, drainPostBase(o.DrainPost), done, say) {
			return
		}
	}
	// The park step sits after the boundary, before anything stops the
	// engine: on admission the weights move to RAM, the lease is held
	// parked, and the stop ladder never runs. A park writes no snapshot:
	// a checkpoint or a llama.cpp-style offload keeps the prompt cache in
	// RAM. vLLM's level-1 sleep discards its KV, but kvSave reads only
	// llama.cpp /slots, so a vLLM engine never had a snapshot to lose.
	if o.Park != nil || o.Hook {
		if line.isParked() && o.Checkpoint {
			// A checkpointed engine cannot shut down while its CUDA calls
			// are locked, so it cannot answer a slot save either.
			say("killing checkpointed %s: it cannot shut down while its CUDA calls are locked", o.Engine)
			line.askStop()
			kill(cmd)
			return
		}
		if line.isParked() {
			say("stopping parked %s instead of parking it again: %s", o.Engine, reason)
		} else if line.park(o, say) {
			return
		}
	}
	// From here every step ends the engine, so the idle slots save their
	// prompt caches first. A parked engine that is about to stop still
	// serves its HTTP API unless it is checkpointed (handled above). A
	// failure here never changes the stop ladder.
	kvSave(o, done, say)
	line.askStop()
	if o.DrainPost != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, o.DrainPost, strings.NewReader(""))
		if o.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+o.APIKey)
		}
		resp, err := http.DefaultClient.Do(req)
		cancel()
		if err != nil {
			say("drain url: %v", err)
		} else {
			resp.Body.Close()
			if wait() {
				return
			}
			say("drain url answered %s but %s is still running", resp.Status, o.Engine)
		}
	}
	if o.Container != "" || o.Compose != "" {
		// The engine lives in containers of ours: stop them through the
		// runtime CLI (their own SIGTERM, then SIGKILL inside the image)
		// instead of signalling the CLI wrapper's process group. A lone
		// container is stopped by the full ID the resolver answered, never
		// the bare name; a Compose project is stopped as a project.
		if stopContainers(o, say) {
			return
		}
	}
	terminate(cmd)
	if wait() {
		return
	}
	say("%s ignored terminate for %s; killing", o.Engine, o.Grace)
	kill(cmd)
}

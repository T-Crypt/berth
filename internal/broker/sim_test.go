// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package broker

// A deterministic property test for the lease table. A seeded driver applies
// a random sequence of acquisitions, cancellations, releases, driver reads and
// ticks against a fake card, and after every step checks the promises the
// scheduler makes. The same driver runs from a byte tape for FuzzBroker, so a
// failing seed or tape replays exactly.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/procs"
)

const (
	simTotal    = 24 * GiB
	simBaseline = GiB
	simWholeMem = 20 * GiB
	simSteps    = 300
)

var simSizes = []uint64{0, GiB, 2 * GiB, 3 * GiB, 4 * GiB, 6 * GiB, 8 * GiB}

// simClock is the broker's clock in the simulation. Advancing it is one of the
// driver's operations; nothing in the simulation sleeps on real time.
type simClock struct{ t time.Time }

func (c *simClock) now() time.Time { return c.t }
func (c *simClock) add(d time.Duration) {
	c.t = c.t.Add(d)
}

// simCard is the fake driver: baseline memory plus whatever processes the test
// has put on the card. It stamps each read with the fake clock, and it is
// Guarded, so admission checks the card's free figure as well as the budget.
// lastReadPids is what the most recent read listed, which is what the broker
// saw when it decided to free a released lease.
type simCard struct {
	mu           sync.Mutex
	total        uint64
	baseline     uint64
	procs        []gpu.Proc
	clk          *simClock
	lastReadPids map[int]bool
}

func (c *simCard) Read(context.Context) (gpu.Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	used := c.baseline
	last := make(map[int]bool, len(c.procs))
	for _, p := range c.procs {
		used += p.Used
		last[p.PID] = true
	}
	free := uint64(0)
	if used <= c.total {
		free = c.total - used
	}
	c.lastReadPids = last
	procsCopy := append([]gpu.Proc(nil), c.procs...)
	return gpu.Snapshot{
		Total: c.total, Used: used, Free: free, Procs: procsCopy,
		At: c.clk.now(), MaxAge: 24 * time.Hour, Guarded: true,
	}, nil
}

func (c *simCard) addProc(p gpu.Proc) {
	c.mu.Lock()
	c.procs = append(c.procs, p)
	c.mu.Unlock()
}

func (c *simCard) removeProc(pid int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, p := range c.procs {
		if p.PID == pid {
			c.procs = append(c.procs[:i], c.procs[i+1:]...)
			return true
		}
	}
	return false
}

func (c *simCard) hasProc(pid int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.procs {
		if p.PID == pid {
			return true
		}
	}
	return false
}

func (c *simCard) listedAtLastRead(pid int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastReadPids[pid]
}

type simOpKind int

const (
	opAcquire simOpKind = iota
	opCancel
	opRelease
	opFree
	opSquatterAdd
	opSquatterRemove
	opAdvance
	opTick
	opCount
)

type simOp struct {
	kind simOpKind
	n    int
}

// simKinds weights the random driver toward the operations that move the state
// machine. A tape picks any kind uniformly.
var simKinds = []simOpKind{
	opAcquire, opAcquire, opAcquire,
	opTick, opTick, opTick,
	opRelease, opRelease,
	opFree, opFree,
	opCancel,
	opSquatterAdd, opSquatterRemove,
	opAdvance,
}

type simResult struct {
	l   *Lease
	err error
}

type simReq struct {
	engine string
	prio   Priority
	needs  uint64
	cancel context.CancelFunc
	ch     chan simResult
	lease  *Lease
	pid    int
	done   bool
}

// simRelease tracks a lease the driver released until the card stops listing
// its memory. removedStep is the step that took the process off the card, or
// -1 while it is still listed.
type simRelease struct {
	pid          int
	releasedStep int
	removedStep  int
}

type simDriver struct {
	t      *testing.T
	label  string
	rng    *rand.Rand
	b      *Broker
	card   *simCard
	clk    *simClock
	tree   *procs.Fake
	next   int
	reqs   []*simReq
	pends  []*simReq
	rel    map[string]*simRelease
	seen   map[string]bool
	squats []int
	step   int
	log    []string
}

// simPatience is how long the driver waits for a goroutine to be scheduled.
// It is wall time: a count of Gosched calls runs out on a busy machine.
const simPatience = 30 * time.Second

func newSimDriver(t *testing.T, label string, rng *rand.Rand) *simDriver {
	clk := &simClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	card := &simCard{total: simTotal, baseline: simBaseline, clk: clk}
	tree := &procs.Fake{Parents: map[int]int{}, Starts: map[int]uint64{}}
	b := New(Config{
		ReleaseGrace: time.Hour,
		DefaultWait:  2 * time.Second,
		JuggleWindow: -1,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		ProcTable:    func() []procs.Proc { return nil },
		Scopes:       func(int) (string, bool) { return "", false },
		ScopeMem:     func(string) (procs.Mem, bool) { return procs.Mem{}, false },
		MemAvailable: func() uint64 { return 16 * GiB },
		MemPressure:  func() float64 { return 0 },
	}, card, tree)
	b.nowFn = clk.now
	b.Tick(context.Background())
	return &simDriver{
		t: t, label: label, rng: rng, b: b, card: card, clk: clk, tree: tree,
		next: 1000, rel: map[string]*simRelease{}, seen: map[string]bool{},
	}
}

// runSim applies steps operations from either the random driver or the tape,
// checks the invariants after every one, and fails with the seed or tape and
// the operation log when one breaks.
func runSim(t *testing.T, seed uint64, tape []byte, steps int) {
	t.Helper()
	label := fmt.Sprintf("seed %d", seed)
	var rngSeed uint64
	if tape != nil {
		tape = append([]byte(nil), tape...)
		rngSeed = hashTape(tape)
		label = fmt.Sprintf("tape %x", tape)
	} else {
		rngSeed = seed
	}
	rng := rand.New(rand.NewPCG(rngSeed, rngSeed^0x9e3779b97f4a7c15))
	s := newSimDriver(t, label, rng)
	defer s.teardown()

	for i := 0; i < steps; i++ {
		op, ok := s.nextOp(tape)
		if !ok {
			break
		}
		if tape != nil {
			tape = tape[2:]
		}
		s.step++
		s.apply(op)
		s.settle()
		if bad := s.check(); len(bad) > 0 {
			t.Fatalf("%s, step %d: invariant violated:\n  %s\noperation log:\n%s",
				label, s.step, strings.Join(bad, "\n  "), strings.Join(s.log, "\n"))
		}
	}
}

func (s *simDriver) nextOp(tape []byte) (simOp, bool) {
	if tape != nil {
		if len(tape) < 2 {
			return simOp{}, false
		}
		return simOp{kind: simOpKind(tape[0] % byte(opCount)), n: int(tape[1])}, true
	}
	kind := simKinds[s.rng.IntN(len(simKinds))]
	return simOp{kind: kind, n: s.rng.IntN(256)}, true
}

// teardown cancels every waiter still queued so no goroutine outlives the run.
func (s *simDriver) teardown() {
	for _, r := range s.pends {
		r.cancel()
	}
	for _, r := range s.pends {
		select {
		case <-r.ch:
		default:
			for end := time.Now().Add(simPatience); time.Now().Before(end); {
				select {
				case <-r.ch:
				default:
					runtime.Gosched()
					continue
				}
				break
			}
		}
	}
	s.pends = nil
}

func (s *simDriver) apply(op simOp) {
	switch op.kind {
	case opAcquire:
		s.acquire(op.n)
		s.log[len(s.log)-1] = fmt.Sprintf("%03d acquire %s", s.step, s.reqs[len(s.reqs)-1].describe())
	case opCancel:
		s.cancelOne(op.n)
	case opRelease:
		s.releaseOne(op.n)
	case opFree:
		s.freeOne(op.n)
	case opSquatterAdd:
		s.squatterAdd(op.n)
	case opSquatterRemove:
		s.squatterRemove(op.n)
	case opAdvance:
		d := time.Duration(op.n%6) * time.Second
		s.clk.add(d)
		s.log = append(s.log, fmt.Sprintf("%03d advance clock by %s", s.step, d))
	case opTick:
		s.log = append(s.log, fmt.Sprintf("%03d tick", s.step))
		s.b.Tick(context.Background())
	}
}

func (r *simReq) describe() string {
	size := "whole card"
	if r.needs > 0 {
		size = fmt.Sprintf("%d MiB", r.needs/gpu.MiB)
	}
	return fmt.Sprintf("%s prio=%s needs=%s", r.engine, r.prio, size)
}

func (s *simDriver) acquire(n int) {
	needs := simSizes[(n/4)%len(simSizes)]
	prio := Priority(n % 4)
	engine := fmt.Sprintf("sim-%d", len(s.reqs)+1)
	ctx, cancel := context.WithCancel(context.Background())
	r := &simReq{engine: engine, prio: prio, needs: needs, cancel: cancel, ch: make(chan simResult, 1)}
	s.reqs = append(s.reqs, r)
	s.pends = append(s.pends, r)
	s.log = append(s.log, "")
	go func() {
		l, err := s.b.Acquire(ctx, Request{Engine: engine, Priority: prio, Pinned: prio == Hold, Needs: needs, Wait: -1}, nil)
		r.ch <- simResult{l: l, err: err}
	}()
	s.waitVisible(r)
}

// waitVisible blocks until the request is either queued or answered. Acquire
// enqueues and schedules under one lock, so once the request is visible its
// queue state is final for this step.
func (s *simDriver) waitVisible(r *simReq) {
	for end := time.Now().Add(simPatience); time.Now().Before(end); {
		select {
		case res := <-r.ch:
			s.removePending(r)
			s.handleResult(r, res)
			return
		default:
		}
		if s.queued(r.engine) {
			return
		}
		runtime.Gosched()
	}
	s.t.Fatalf("%s: request %s never became visible to the broker", s.label, r.engine)
}

func (s *simDriver) waitResult(r *simReq) simResult {
	for end := time.Now().Add(simPatience); time.Now().Before(end); {
		select {
		case res := <-r.ch:
			return res
		default:
		}
		runtime.Gosched()
	}
	s.t.Fatalf("%s: request %s never answered", s.label, r.engine)
	return simResult{}
}

func (s *simDriver) queued(engine string) bool {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	for _, w := range s.b.queue {
		if w.engine == engine {
			return true
		}
	}
	return false
}

func (s *simDriver) removePending(r *simReq) {
	for i, q := range s.pends {
		if q == r {
			s.pends = append(s.pends[:i], s.pends[i+1:]...)
			return
		}
	}
}

func (s *simDriver) handleResult(r *simReq, res simResult) {
	r.done = true
	if res.err != nil || res.l == nil {
		return
	}
	r.lease = res.l
	pid := s.next
	s.next++
	start := uint64(pid) * 7919
	s.tree.Starts[pid] = start
	r.pid = pid
	res.l.Attach(pid)
	size := r.needs
	if size == 0 {
		size = simWholeMem
	}
	s.card.addProc(gpu.Proc{PID: pid, Start: start, Name: r.engine, Used: size})
}

// settle collects answers and drain requests that landed during this step, so
// a holder the broker asked to drain releases before the invariants run.
func (s *simDriver) settle() {
	for {
		progressed := false
		for i := 0; i < len(s.pends); {
			r := s.pends[i]
			select {
			case res := <-r.ch:
				s.removePending(r)
				s.handleResult(r, res)
				progressed = true
			default:
				if !s.queued(r.engine) {
					res := s.waitResult(r)
					s.removePending(r)
					s.handleResult(r, res)
					progressed = true
				} else {
					i++
				}
			}
		}
		for _, r := range s.reqs {
			if r.lease == nil {
				continue
			}
			select {
			case why := <-r.lease.Drains():
				s.log = append(s.log, fmt.Sprintf("    %s asked to drain: %s", r.engine, why))
				s.releaseReq(r)
				progressed = true
			default:
			}
		}
		if !progressed {
			return
		}
	}
}

func (s *simDriver) leaseIn(id string) *lease {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.b.leases[id]
}

func (s *simDriver) seconds(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func (s *simDriver) cancelOne(n int) {
	if len(s.pends) == 0 {
		s.log = append(s.log, fmt.Sprintf("%03d cancel: nothing waiting", s.step))
		return
	}
	r := s.pends[s.seconds(n)%len(s.pends)]
	s.log = append(s.log, fmt.Sprintf("%03d cancel %s", s.step, r.engine))
	r.cancel()
	res := s.waitResult(r)
	s.removePending(r)
	s.handleResult(r, res)
}

func (s *simDriver) releaseOne(n int) {
	var cands []*simReq
	for _, r := range s.reqs {
		if r.lease == nil {
			continue
		}
		if _, released := s.rel[r.lease.ID()]; released {
			continue
		}
		l := s.leaseIn(r.lease.ID())
		if l != nil && (l.state == active || l.state == draining) {
			cands = append(cands, r)
		}
	}
	if len(cands) == 0 {
		s.log = append(s.log, fmt.Sprintf("%03d release: no holder", s.step))
		return
	}
	r := cands[s.seconds(n)%len(cands)]
	s.log = append(s.log, fmt.Sprintf("%03d release %s", s.step, r.engine))
	s.releaseReq(r)
}

func (s *simDriver) releaseReq(r *simReq) {
	if r.lease == nil {
		return
	}
	id := r.lease.ID()
	if _, ok := s.rel[id]; ok {
		return
	}
	s.rel[id] = &simRelease{pid: r.pid, releasedStep: s.step, removedStep: -1}
	r.lease.Release()
}

func (s *simDriver) freeOne(n int) {
	var ids []string
	for id, rec := range s.rel {
		if rec.removedStep < 0 && s.card.hasProc(rec.pid) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		s.log = append(s.log, fmt.Sprintf("%03d free: no released lease still listed", s.step))
		return
	}
	sort.Strings(ids)
	rec := s.rel[ids[s.seconds(n)%len(ids)]]
	s.card.removeProc(rec.pid)
	rec.removedStep = s.step
	s.log = append(s.log, fmt.Sprintf("%03d driver stops listing pid %d (lease %s)", s.step, rec.pid, ids[s.seconds(n)%len(ids)]))
}

func (s *simDriver) squatterAdd(n int) {
	pid := s.next
	s.next++
	start := uint64(pid) * 7919
	mem := uint64(1+(n%8)) * GiB
	s.card.addProc(gpu.Proc{PID: pid, Start: start, Name: "squatter", Used: mem})
	s.squats = append(s.squats, pid)
	s.log = append(s.log, fmt.Sprintf("%03d squatter pid %d appears with %d MiB", s.step, pid, mem/gpu.MiB))
}

func (s *simDriver) squatterRemove(n int) {
	if len(s.squats) == 0 {
		s.log = append(s.log, fmt.Sprintf("%03d squatterRemove: none", s.step))
		return
	}
	i := s.seconds(n) % len(s.squats)
	pid := s.squats[i]
	s.squats = append(s.squats[:i], s.squats[i+1:]...)
	s.card.removeProc(pid)
	s.log = append(s.log, fmt.Sprintf("%03d squatter pid %d leaves", s.step, pid))
}

// check asserts what broker.go promises. It runs with b.mu held and returns
// every violation found, so the message names all of them.
func (s *simDriver) check() []string {
	b := s.b
	b.mu.Lock()
	defer b.mu.Unlock()
	var bad []string

	// (a) Admission: a lease that just became active was granted only when
	// the card's budget, and for a guarded card its free figure, covered the
	// grant. The budget is the scheduler's own arithmetic (evaluate's
	// ceiling minus the other holders' budgets), computed with b's helpers.
	for id, l := range b.leases {
		if l.state != active || s.seen[id] {
			continue
		}
		s.seen[id] = true
		if l.needs > 0 {
			var held uint64
			for oid, o := range b.leases {
				if oid != id {
					held += b.budget(o)
				}
			}
			if ceil := b.ceiling(); held+l.needs > ceil {
				bad = append(bad, fmt.Sprintf("lease %s (%s) granted %d MiB with %d MiB held, over the %d MiB ceiling",
					id, l.engine, l.needs/gpu.MiB, held/gpu.MiB, ceil/gpu.MiB))
			}
			if b.snap.Guarded && sat(b.snap.Free, b.cfg.Reserve) < l.needs {
				bad = append(bad, fmt.Sprintf("lease %s (%s) granted %d MiB while the driver showed %d MiB free",
					id, l.engine, l.needs/gpu.MiB, b.snap.Free/gpu.MiB))
			}
		} else {
			// The whole-card path grants beside parked engines only: no other
			// lease may be active, draining, parking or releasing.
			for oid, o := range b.leases {
				if oid == id {
					continue
				}
				if o.state != parked && !o.awaitingGrant() {
					bad = append(bad, fmt.Sprintf("whole-card lease %s (%s) granted beside %s in state %s",
						id, l.engine, oid, o.state))
				}
			}
			// With no squatter listed, "the whole card" means nothing else
			// is on it: the card's used memory is its baseline.
			if len(b.snap.Procs) == 0 && b.snap.Used != b.snap.Baseline() {
				bad = append(bad, fmt.Sprintf("whole-card lease %s granted with %d MiB used above a %d MiB baseline",
					id, b.snap.Used/gpu.MiB, b.snap.Baseline()/gpu.MiB))
			}
		}
	}

	// (b) Whole-card exclusivity holds at every step, not only at the grant.
	for id, l := range b.leases {
		if l.state != active || l.needs != 0 {
			continue
		}
		for oid, o := range b.leases {
			if oid != id && o.state == active {
				bad = append(bad, fmt.Sprintf("whole-card leases %s and %s are active together", id, oid))
			}
		}
	}

	// (d) Every waiter that is not granted carries a reason, and (e) the queue
	// holds no lease that is also active.
	for _, w := range b.queue {
		if w.lastWait == "" {
			bad = append(bad, fmt.Sprintf("waiter %s (%s) has no wait reason", w.id, w.engine))
		}
		if l, ok := b.leases[w.id]; ok && l.state != waiting {
			bad = append(bad, fmt.Sprintf("queue holds %s while it is %s", w.id, l.state))
		}
	}

	// (c) A released lease is freed only by a card read that no longer lists
	// its process, and its memory stays counted until then: the admission
	// check above includes it through b.budget while it is in b.leases.
	for id, rec := range s.rel {
		if _, held := b.leases[id]; held {
			continue
		}
		if rec.removedStep < 0 {
			bad = append(bad, fmt.Sprintf("released lease %s left the table while the card still listed pid %d", id, rec.pid))
			continue
		}
		if rec.removedStep >= s.step {
			bad = append(bad, fmt.Sprintf("released lease %s freed in the step it was removed", id))
		}
		if s.card.listedAtLastRead(rec.pid) {
			bad = append(bad, fmt.Sprintf("released lease %s freed while the last card read still lists pid %d", id, rec.pid))
		}
	}
	sort.Strings(bad)
	return bad
}

func hashTape(tape []byte) uint64 {
	h := uint64(1469598103934665603)
	for _, b := range tape {
		h ^= uint64(b)
		h *= 1099511628211
	}
	return h
}

// seedTape expands a seed into a byte tape for FuzzBroker's corpus. The tape
// is the operation stream the fuzz target consumes.
func seedTape(seed uint64) []byte {
	out := make([]byte, 40)
	x := seed
	for i := range out {
		x += 0x9E3779B97F4A7C15
		z := x
		z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
		z = (z ^ (z >> 27)) * 0x94D049BB133111EB
		z ^= z >> 31
		out[i] = byte(z)
	}
	return out
}

// TestBrokerSimProperty runs the seeded driver for a fixed list of seeds.
func TestBrokerSimProperty(t *testing.T) {
	seeds := make([]uint64, 64)
	for i := range seeds {
		seeds[i] = uint64(i)*0x9E3779B97F4A7C15 + 1
	}
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			t.Parallel()
			runSim(t, seed, nil, simSteps)
		})
	}
}

// FuzzBroker feeds a byte tape through the same driver. go test runs only the
// seed corpus; a failing input is the operation log to replay.
func FuzzBroker(f *testing.F) {
	for i := 0; i < 64; i++ {
		f.Add(seedTape(uint64(i)*0x9E3779B97F4A7C15 + 1))
	}
	f.Fuzz(func(t *testing.T, tape []byte) {
		if len(tape) < 2 {
			return
		}
		runSim(t, 0, tape, simSteps)
	})
}

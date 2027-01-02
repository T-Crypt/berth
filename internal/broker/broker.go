// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

// Package broker owns the lease table for one GPU. It decides who gets the
// card, asks holders to drain, attributes every GPU process to a lease, and
// reports the ones nobody leased. It never kills anything.
package broker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/T-Crypt/berth/internal/eventlog"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/host"
	"github.com/T-Crypt/berth/internal/park"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runs"
	"github.com/T-Crypt/berth/internal/swapcost"
)

type Priority int

const (
	Batch Priority = iota
	Interactive
	Foreground
	// Hold outranks every engine: a game, a call, an app the operator
	// pinned. Holds are pinned too, so nothing at any priority drains one.
	Hold
)

func (p Priority) String() string {
	switch p {
	case Batch:
		return "batch"
	case Foreground:
		return "foreground"
	case Hold:
		return "hold"
	}
	return "interactive"
}

func ParsePriority(s string) (Priority, error) {
	switch strings.ToLower(s) {
	case "", "interactive":
		return Interactive, nil
	case "batch":
		return Batch, nil
	case "foreground":
		return Foreground, nil
	case "hold":
		return Hold, nil
	}
	return Interactive, fmt.Errorf("unknown priority %q (batch, interactive, foreground, hold)", s)
}

type state int

const (
	waiting state = iota
	active
	draining  // asked to give the berth back
	parking   // the runner is calling the engine's park adapter
	parked    // parked in RAM; only its residual stays on the card
	releasing // connection gone; waiting for its GPU processes to let go
	stuck     // released, but its processes still hold memory past ReleaseGrace
)

func (s state) String() string {
	return [...]string{"waiting", "active", "draining", "parking", "parked", "releasing", "stuck"}[s]
}

// Reporter hears about squatters (GPU processes no lease accounts for)
// and alert-level crossings; it only ever reports, never touches a process.
type Reporter interface {
	Squatter(appeared bool, card string, p gpu.Proc)
	// Alert hears a threshold or danger level crossing (warn/crit) from
	// the alert evaluator; like Squatter it only ever reports.
	Alert(level, key, message, card string)
}

type Config struct {
	// Card is the card's name on its node (gpu0, gpu1), stamped on every
	// event this broker emits. Events and IDs are the node's event stream and
	// lease number counter, shared by every card's broker so a machine has
	// one ordered stream and no two leases share an ID. Each defaults to the
	// broker's own, as for a node with one card.
	Card   string
	Events *eventlog.Log
	IDs    *atomic.Uint64
	// Seq is the node's arrival order, shared like IDs: every card orders
	// its queue by it, so a lease on several cards stands in the same
	// place on each of them. Defaults to the broker's own.
	Seq *atomic.Uint64

	Poll         time.Duration // how often the card is read
	Reserve      uint64        // bytes never handed out
	APUHeadroom  uint64        // minimum host MemAvailable for APU admission; 0 = 2 GiB
	ReleaseGrace time.Duration // how long a released lease's processes may linger before it is reported stuck
	DefaultWait  time.Duration // how long Acquire waits when the request names no limit
	Allow        []string      // process-name substrings that are never squatters
	RunsDir      string        // where berth run records unprotected runs; "" = none
	// CardAddr is the governed card's PCI address in sysfs form when
	// --gpu named it, so a card that is in a VM at start is found by its
	// own address, not by a scan that cannot choose between two.
	CardAddr string
	// CountersFile keeps the collisions board across restarts and reboots:
	// read at start, rewritten after any tick that changed a count. "" = the
	// board starts at zero with every daemon, as before.
	CountersFile string
	// Order ranks engines (lease groups, else names) for juggles, first is
	// best; empty = rank by card-hours over the last 7 days (UsageFile).
	Order []string
	// JuggleWindow: an equal-priority drain of a holder granted less than
	// this ago is a juggle, decided by rank. 0 = DefaultJuggleWindow; < 0 = off.
	JuggleWindow time.Duration
	// PreemptAfter bounds the boundary wait of a drain for a strictly
	// higher-priority waiter: after it the runner stops the engine instead
	// of waiting for an idle slot. 0 = no ceiling.
	PreemptAfter time.Duration
	// AgeAfter decides when a batch waiter ranks as interactive: 0 is
	// automatic (max(10 minutes, 4 times its engine's measured start)), a
	// negative value turns aging off, and a positive value is the fixed
	// limit.
	AgeAfter time.Duration
	// UsageFile keeps the card-hours per engine across restarts; "" = memory only.
	UsageFile string
	// FootprintFile keeps the VRAM footprints measured per engine across
	// restarts; "" = memory only.
	FootprintFile string
	// SwapCost is the book of measured switch times the broker may price
	// starts from, for the start estimate in the wait reasons; nil = no
	// estimate, the reasons carry the place only.
	SwapCost *swapcost.Book
	// Busy reports whether a lease's engine is serving now (a request in
	// flight, queued work, a model loading). Only a busy holder can be in a
	// juggle; an idle one hands the card over at once. nil, or known=false,
	// counts as busy.
	Busy func(key string) (busy, known bool)
	// BusySince limits a reading to a grant or the end of a batch grace.
	// Without it the broker uses Busy alone.
	BusySince func(key string, since time.Time) (busy, known bool)
	// Comfy are the node's configured ComfyUI engines (run name, base URL).
	// When an unprotected run of one squats the card, a waiter asks it to
	// unload its models through its own /free and waits for the memory,
	// instead of granting a load onto weights that can only die. Empty = off.
	Comfy []ComfyEngine
	// ReattachWindow is how long a starting daemon holds new grants while
	// engines that lost the previous daemon mid-run are still alive and
	// due to re-attach.
	ReattachWindow time.Duration
	// Park admission and eviction, from [park]. ParkFloor is the RAM a
	// park must leave free, the park margin plus the gateway's headroom
	// floor, in bytes; ParkMax caps what all parked engines may hold
	// together; ParkTTL is how long a park lasts; ParkResidualMax is how
	// much card memory a parked engine may keep and still count as
	// parked; ParkPressure is the memory-pressure "some avg10" figure
	// that evicts a parked engine. A zero keeps the default.
	ParkFloor       uint64
	ParkMax         uint64
	ParkTTL         time.Duration
	ParkResidualMax uint64
	ParkPressure    float64
	// MemAvailable reads the kernel's available RAM; nil = the real
	// reading. MemPressure reads the same file's pressure figure; nil =
	// the real reading, 0 when it cannot be read. Tests fake them.
	MemAvailable func() uint64
	MemPressure  func() float64
	// Ledger is the machine's parking RAM, shared by every card's broker;
	// nil = this card's parks only.
	Ledger *park.Ledger
	// ProcTable lists every process on the machine (procs.List on Linux):
	// pid, parent, start time, name. Each tick the broker records every
	// descendant of an attached lease under that lease, so a child that
	// escapes before any GPU poll is still the lease's. nil = no table.
	ProcTable func() []procs.Proc
	// Containers reads a process's runtime container id (procs.Container
	// on Linux); "" = a host process. Tests fake it. A GPU process whose
	// container is one an attached lease names belongs to that lease.
	Containers func(pid int) (string, bool)
	// Scopes reads a process's Berth scope (procs.Scope on Linux): the
	// path of the berth-*.scope cgroup it runs in, "" for a process
	// outside one. Tests fake it. A GPU process in the scope an attached
	// lease recorded belongs to that lease.
	Scopes func(pid int) (string, bool)
	// ScopeMem reads a Berth scope's cgroup memory (procs.ScopeMem on
	// Linux). A parked engine holds its scope's anon plus shmem in RAM,
	// far less than its VRAM footprint when its weights sit in page
	// cache. nil = procs.ScopeMem; tests fake it.
	ScopeMem func(scope string) (procs.Mem, bool)
	// OOMScoreAdj sets a process's oom_score_adj and returns its old
	// value (procs.SetOOMScoreAdj). A parked engine is raised to the top,
	// so the kernel or earlyoom kills it before a running job. nil =
	// procs.SetOOMScoreAdj; tests fake it.
	OOMScoreAdj func(pid, adj int) (int, error)
	// ContainerName resolves a container id to its runtime name (docker,
	// then podman, inspect), or a Proxmox LXC id to its hostname; "" when
	// none answers. Used to name a stowaway's container in the report;
	// never affects scheduling.
	ContainerName func(id string) string
	Version       string
	Reporter      Reporter
	Log           *slog.Logger
}

type Request struct {
	Engine   string
	Group    string // the engine family a lease counts for (llama-swap's models); "" = Engine
	Priority Priority
	Needs    uint64 // bytes; 0 = the whole card
	// LearnSize: with Needs 0, the lease takes the most this engine has
	// been measured holding plus the load headroom, not the whole card. An
	// engine never measured still takes the whole card.
	LearnSize bool
	Wait      time.Duration
	// Pinned: never a drain victim. A hold (berth hold, a game claim) or an
	// app that must not be stopped (berth run --pinned) keeps the card until
	// it lets go; waiters are told who pins it.
	Pinned bool
	// Training: berth train. The lease is a pinned hold on the whole card
	// with no wait deadline, and it locks the card: while it holds or waits
	// there, every request that is not a training is refused at once.
	Training bool
	// Switched: a person asked for this engine (the wake page's Launch,
	// /v1/berth/switch). It is the last switch, so it never loses a
	// juggle, and inside the juggle window a request no person made does
	// not take the card back from it.
	Switched bool
	// Parked: a re-attach of an engine whose weights are parked in RAM. Its
	// lease comes back parked, so a waiter builds beside its residual and a
	// resume wakes it, as before the daemon restarted.
	Parked bool
	// Lend: the engine was started with lend calls (its entry says
	// lend = "hook"), so this lease is asked to give part of the card to a
	// sized waiter that does not fit, instead of being drained for one.
	Lend bool
	// WholeMachine: the engine needs the machine to itself (its entry says
	// whole_machine = true). Nothing parks while it waits, and it is never
	// granted beside a parked engine.
	WholeMachine bool
	// LendID and LentBytes: a re-attach of a holder the last daemon had
	// confirmed a lend for. The lease comes back `lent` with that ticket
	// and those bytes, counting its budget less the lend until the card
	// has room and the engine takes it back.
	LendID    string
	LentBytes uint64
	// MinTurn is a minimum turn: while the lease is younger than it after
	// the grant, no waiter drains it, whatever the waiter's priority,
	// except a hold (a game, a call, the operator's own berth hold). When
	// the turn ends the normal rules apply. A re-attach goes on with the
	// turn it was in (Held). 0 = off.
	MinTurn time.Duration
	// Held is how long a re-attach's engine had held the card since its
	// last grant or resume, under the daemon that went away.
	Held time.Duration
	// ParkTTL is how long the lease may stay parked before the broker
	// stops its engine, in place of the node's ParkTTL. 0 = the node's.
	ParkTTL time.Duration
	// Window holds the lease to set hours: it is not granted outside them,
	// and its holder is drained when they close. The zero value is no
	// window.
	Window proto.Window
	// Containers are the containers the engine runs in: Acquire takes the
	// names the operator gave (--container), the attach resolves the full
	// IDs, a Compose engine's whole project arriving as one set. A GPU
	// process inside any of them belongs to the lease.
	Containers []string
}

// ident is a process identity. PIDs are reused, so a PID only means the same
// process while its start time matches.
type ident struct {
	pid   int
	start uint64
}

type lease struct {
	// gang is the lease's shares on its other cards, nil for a lease on
	// one card. A share is never granted alone (see AcquireAll).
	gang     *gang
	id       string
	engine   string
	group    string
	lostTo   losses
	reattach bool // re-attached after a daemon restart: granted is the re-attach, not a fresh switch
	pinned   bool // never drained (Request.Pinned)
	training bool // locks the card (Request.Training)
	// lockCh tells Acquire why the broker removed the waiter.
	lockCh   chan string
	switched bool // a person's switch (Request.Switched)
	minTurn  time.Duration
	// A reader without sample times can still be reporting the previous
	// turn after a resume. Leave its first check to the next device tick.
	waitTurnPoll bool
	// unused: since the grant the engine was read up and idle, and never
	// busy. A probe started it, nobody asked it anything, so it has no
	// minimum turn to keep. served: it was read busy once.
	unused  bool
	served  bool
	parkTTL time.Duration // 0 = the node's
	window  proto.Window  // zero = no window
	prio    Priority
	// basePrio is the class the lease asked for, or the operator set; prio
	// differs from it while a booking holds (booking.go).
	basePrio Priority
	// booking is the ID of the booking that sets prio now, "" when none.
	booking string
	// operatorPrio: berth queue prio set the class, and no booking moves it.
	operatorPrio bool
	needs        uint64
	state        state
	pid          int
	pidStart     uint64
	// goneTicks counts the consecutive ticks that saw the attached pid
	// gone (no process with its start time); the reaper needs two, so a
	// pid lookup hiccup on one tick cannot free a live lease.
	goneTicks uint64
	// containers are the full IDs of the runtime containers the engine
	// runs in (empty for a host process).
	containers []string
	// scope is the berth-*.scope path the attached engine runs in
	// ("" when it runs outside one). A cgroup is inherited on fork, so
	// every process under that path is the lease's, however its process
	// tree is shaped.
	scope              string
	gpu                map[ident]gpu.Proc
	desc               map[ident]struct{} // descendants recorded while the lease ran
	contested          uint64             // squatter bytes on the card when granted
	peak               uint64             // most memory its processes were measured holding
	ram                uint64             // active, parking or parked: its scope's anon + shmem at the last read; 0 = no reading
	ramPeak            uint64             // the most ram read while active this run
	oomWas             map[ident]int      // parked: each process's oom_score_adj before the park raised it
	ramLearned         bool               // this park's reading is recorded as the engine's park cost
	ramHot             uint64             // its scope's anon + shmem when the park was admitted, before any of it moved
	releaseBaseline    uint64             // guarded probes: unattributed driver baseline before this lease loaded
	releaseGTTBaseline uint64             // APU shared pool must return independently
	contestedGTT       uint64
	arrived            time.Time
	granted            time.Time
	released           time.Time
	// releasedRead and parkedRead are the card reads started when the lease
	// was released or its park call was done: only a tick whose read is
	// later frees it or marks it parked. Clock-free, so a coarse clock
	// (Windows, ~15 ms) cannot put a read before the release in its quantum.
	releasedRead uint64
	parkedRead   uint64
	// arrivedN, grantedN and parkedN order the lease among the others by
	// the broker's own count, not the clock: on a coarse clock (Windows)
	// two leases granted in one quantum would otherwise tie, and which one
	// is older, and so drained first, would be arbitrary.
	arrivedN, grantedN, parkedN uint64
	// bumpedN is set by berth queue bump: within its priority class the
	// latest bump goes first, ahead of every waiter never bumped.
	bumpedN uint64
	// aged is set once a batch waiter has waited past its aging limit:
	// from then on it ranks as interactive, for ordering and for drain
	// decisions, while it waits. A holder keeps its own class.
	aged bool
	// drainMax is the ceiling last sent in this lease's Drain: 0 means the
	// runner waits at its boundary with no limit. A higher-priority waiter
	// that arrives during the drain replaces a looser ceiling.
	drainMax time.Duration
	// A stop asks for an exit even if a waiter started this drain.
	// A refused drain ends the request and leaves the engine active.
	stopRequested bool
	// A parked engine is still in RAM if its runner refuses the drain.
	drainFromPark bool
	// drainRetryAt is when a drain the runner refused may be asked again.
	// Until then the scheduler leaves the lease alone, so a boundary
	// that stays unreadable cannot spin the drain loop.
	drainRetryAt time.Time
	// parkedAt is when the lease became parked; parkedCall is when the
	// runner said its park call was done (the parked transition waits for
	// a later card read). resumed marks a waiting lease that came from
	// parked: its grant goes out on resumeCh, not grantCh. beside is the
	// note a beside-parked grant carries, read at the grant.
	parkedAt   time.Time
	parkedCall time.Time
	resumed    bool
	wakeID     uint64 // the wake in progress, through Awake or refusal
	wakeReady  bool   // the probe passed while a drain was in progress
	beside     string
	sized      string // how a LearnSize request got its size, for the grant line

	// The lend sub-state (docs/design.md): at most one open lend per holder,
	// and never a park at the same time. lentBytes is what the engine said it
	// gave; it counts against the card no more only once a card read newer
	// than lentRead (b.reads when the engine answered) shows the memory free.
	// lendAsked is when the ask went out and lentAt when the engine answered,
	// for rule 4's grace (lendOverdue); noLend names the
	// waiter a lend failed for, so that waiter drains instead of asking the
	// same holder again; lendRetry is the last return ask, so a retry waits a
	// second instead of calling the engine every tick.
	lend      lendState
	lentBytes uint64
	lentID    string
	lentTo    *lease
	lentRead  uint64
	lendAsked time.Time
	lentAt    time.Time
	noLend    *lease
	lendRetry time.Time
	// lendCap is the run's declaration that its engine has lend calls
	// (Request.Lend); the broker never asks a lease that did not declare it.
	lendCap bool
	// wholeMachine is Request.WholeMachine.
	wholeMachine bool

	grantCh  chan struct{}
	resumeCh chan struct{}
	drainCh  chan Drain
	waitCh   chan string
	yieldCh  chan time.Duration // Yield; only the newest is kept
	// lendAsk and returnAsk are the asks the broker made and this lease's
	// runner has not picked up yet; lendSig and returnSig wake its connection.
	// One ask of each kind per lease, so a runner that stops reading loses
	// nothing: the next ask replaces the unread one.
	lendAsk   *LendAsk
	returnAsk *ReturnAsk
	lendSig   chan struct{}
	returnSig chan struct{}
	lastWait  string
}

func (l *lease) used() uint64 {
	var n uint64
	for _, p := range l.gpu {
		n += p.Used
	}
	return n
}

func (l *lease) gttUsed() uint64 {
	var n uint64
	for _, p := range l.gpu {
		n += p.GTT
	}
	return n
}

// awaitingGrant is whether l came back from a park and still waits for the
// grant that wakes it: its weights are in RAM, so what it keeps on the card
// is only the residual the driver measures, and every admission rule of a
// parked engine is its rule too.
func (l *lease) awaitingGrant() bool {
	return l.state == waiting && l.resumed
}

// An engine poll can land between device ticks. Check the latest
// reading when a waiter could take the card before the turn ends.
func (b *Broker) inTurn(l *lease, now time.Time) bool {
	if l.minTurn <= 0 || now.Sub(l.granted) >= l.minTurn {
		return false
	}
	if !l.waitTurnPoll {
		b.readTurn(l)
	}
	return !l.unused
}

// effectivePrio is the class a waiter ranks by: a batch waiter that waited
// past its aging limit ranks as interactive, so a stream of later
// interactive requests cannot starve it. It never lifts a waiter over
// foreground or hold, and it does not change the class a granted holder
// keeps.
func (l *lease) effectivePrio() Priority {
	if l.aged && l.prio == Batch {
		return Interactive
	}
	return l.prio
}

// defaultAgeAfter is how long a batch waiter waits before it ranks as
// interactive when Berth has not measured its engine's start.
const defaultAgeAfter = 10 * time.Minute

// drainRetryPause is how long a lease the runner refused to drain stays
// active before the scheduler may ask again. A var so a test can shorten it.
var drainRetryPause = 30 * time.Second

// ageLimit is how long w waits before it ages: 0 when aging is off, the
// fixed AgeAfter when set, and otherwise max(10 minutes, four of its
// engine's measured starts). A job whose own load takes long is not
// promoted before it could ever have loaded.
func (b *Broker) ageLimit(w *lease) time.Duration {
	switch {
	case b.cfg.AgeAfter < 0:
		return 0
	case b.cfg.AgeAfter > 0:
		return b.cfg.AgeAfter
	}
	if b.cfg.SwapCost != nil {
		if es := b.cfg.SwapCost.Estimate(w.key(), b.startTier(w)); es.Known {
			if d := 4 * es.Took; d > defaultAgeAfter {
				return d
			}
		}
	}
	return defaultAgeAfter
}

// ageWaiters promotes every batch waiter whose wait has reached its aging
// limit, once, and says so in the event stream. Called with b.mu held.
func (b *Broker) ageWaiters(now time.Time) {
	for _, w := range b.queue {
		if w.aged || w.prio != Batch || !w.window.Contains(now) {
			continue
		}
		limit := b.ageLimit(w)
		if limit <= 0 {
			continue
		}
		waited := now.Sub(w.arrived)
		if waited < limit {
			continue
		}
		w.aged = true
		detail := fmt.Sprintf("batch waiter aged %s; ranked as interactive", waited.Round(time.Second))
		b.emit(proto.Event{Kind: proto.EvPromoted, Lease: w.id, Engine: w.engine, Detail: detail})
		b.log.Info("aged batch waiter", "lease", w.id, "engine", w.engine, "waited", waited.Round(time.Second))
	}
}

// A device tick or a waiter can arrive before the first engine poll
// of this grant. The previous grant's last sample can still be fresh.
func (b *Broker) holderBusy(l *lease) (busy, known bool) {
	if b.cfg.BusySince != nil {
		return b.cfg.BusySince(l.key(), l.granted)
	}
	if b.cfg.Busy != nil {
		return b.cfg.Busy(l.key())
	}
	return false, false
}

// Seeing a request once protects the rest of the turn, including
// idle gaps. Without a reading an unused engine may be serving again.
func (b *Broker) readTurn(l *lease) {
	if l.served {
		return
	}
	busy, known := b.holderBusy(l)
	l.served = known && busy
	l.unused = known && !busy
}

func (b *Broker) noteServed() {
	if b.cfg.Busy == nil && b.cfg.BusySince == nil {
		return
	}
	for _, l := range b.leases {
		if l.state == active && l.minTurn > 0 {
			l.waitTurnPoll = false
			b.readTurn(l)
		}
	}
}

// turnWhy is the line a waiter blocked by l's minimum turn is told.
func (l *lease) turnWhy(now time.Time) string {
	return fmt.Sprintf("%s has its minimum turn, %s left", l.engine, (l.minTurn - now.Sub(l.granted)).Round(time.Second))
}

// newLease builds the lease one request becomes: the same shape Acquire
// queues and Reattach grants at once.
func newLease(id string, r Request, now time.Time) *lease {
	return &lease{
		id:           id,
		engine:       r.Engine,
		group:        r.Group,
		prio:         r.Priority,
		basePrio:     r.Priority,
		needs:        r.Needs,
		pinned:       r.Pinned,
		training:     r.Training,
		lockCh:       make(chan string, 1),
		switched:     r.Switched,
		minTurn:      r.MinTurn,
		parkTTL:      r.ParkTTL,
		window:       r.Window,
		lendCap:      r.Lend,
		wholeMachine: r.WholeMachine,
		gpu:          map[ident]gpu.Proc{},
		desc:         map[ident]struct{}{},
		arrived:      now,
		grantCh:      make(chan struct{}),
		resumeCh:     make(chan struct{}, 1),
		drainCh:      make(chan Drain, 1),
		waitCh:       make(chan string, 8),
		yieldCh:      make(chan time.Duration, 1),
		lendSig:      make(chan struct{}, 1),
		returnSig:    make(chan struct{}, 1),
	}
}

type squatter struct {
	id   ident
	proc gpu.Proc
	run  string // the unprotected run it descends from, if any
	// container is the runtime container the process holds memory in
	// (lowercase, full ID), "" for a host process; containerName is the
	// name a lease gave it, "" when no lease named it.
	container     string
	containerName string
	seen          time.Time
}

type Broker struct {
	cfg   Config
	probe gpu.Probe
	tree  procs.Tree
	log   *slog.Logger
	// nowFn is the broker's clock. Tests pin it to replay a coarse clock
	// quantum; with it nil the broker reads the wall clock.
	nowFn func() time.Time
	// reads counts the card reads started, bumped before each probe read.
	reads atomic.Uint64

	mu       sync.Mutex
	snap     gpu.Snapshot
	stranded strandedMem // memory the total still counts for ended processes (#397)
	probeErr error
	// cardAddr is the governed card's PCI function in sysfs form
	// ("0000:01:00.0"), remembered from the last successful snapshot and
	// found by scan when the probe fails and no reading ever came.
	// cardState is "" normal, CardPassthrough or CardDetaching, and
	// cardDriver is the driver bound at the last look.
	cardAddr   string
	cardState  string
	cardDriver string
	// squatClamped is whether the squatter total was last capped at the
	// card's used figure (boundSquat); a change of that state logs once.
	squatClamped bool
	leases       map[string]*lease // granted: active, draining, releasing
	queue        []*lease
	squatters    map[ident]*squatter
	// containerNames caches container id -> runtime name ("" while unknown
	// or resolving); containerAsked marks the ids already sent to resolve.
	containerNames map[string]string
	containerAsked map[string]bool
	// comfyPoked is the last unload ask per ComfyUI engine, rate limiting
	// comfyPoke while a waiter is blocked.
	comfyPoked map[string]time.Time
	runs       []runs.Record
	started    time.Time
	// reattachLapsed is set once the restart window has ended and the
	// one-time warning about runs still due has been considered.
	reattachLapsed bool
	// refusedYet is the last not-yet reason logged per run, by PID: the run
	// asks again every 2 s, and the log needs each reason once.
	refusedYet map[int]string

	counters proto.Counters
	// saved is the board as last written to cfg.CountersFile; saveMu keeps
	// two writers off the file, saveFailed logs a failing write once.
	saved      proto.Counters
	saveMu     sync.Mutex
	saveFailed bool

	verdicts map[lossID]verdict // losing engine and winning lease -> verdict
	batches  map[string]*batch  // berth batch: engine or group -> its batch
	cordoned bool               // berth cordon: grant only holds
	bookings []proto.Booking    // this card's schedule (SetBookings)
	parkOff  bool               // berth park off: drains stop their engine, nothing parks
	// tracked is the claim watcher's last scan: a process (and every child)
	// a track claim names. Its card memory is the claim's, never a stowaway.
	tracked    map[int]string
	claimed    map[ident]claimedProc // this tick's card memory under tracked processes
	claims     []proto.Claim
	usage      usage
	usageAt    time.Time // last tick credited to usage
	usageSaved time.Time
	usageDirty bool
	// footprints is the VRAM each engine's leases held at their peak, per
	// engine key (group, else name): an estimate of what a run needs, shown
	// as EST. VRAM, never a reservation. The save state keeps the file's
	// writes out of the tick's lock, like saved does for the board.
	footprints     footprints
	footprintDirty bool
	footSaveMu     sync.Mutex
	footSaveFailed bool
}

type claimedProc struct {
	claim string
	proc  gpu.Proc
}

// SetClaims takes the claim watcher's latest scan: the processes track and
// hold claims name (pid -> claim) and the state of every rule, for Status.
func (b *Broker) SetClaims(tracked map[int]string, states []proto.Claim) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tracked, b.claims = tracked, states
}

// trackedBy is the claim a process belongs to, if any: the process itself
// or an ancestor is one the watcher matched.
func (b *Broker) trackedBy(pid int) string {
	if name, ok := b.tracked[pid]; ok {
		return name
	}
	for root, name := range b.tracked {
		if procs.DescendsFrom(b.tree, pid, root) {
			return name
		}
	}
	return ""
}

func (b *Broker) claimedBytes() uint64 {
	var n uint64
	for _, c := range b.claimed {
		n += c.proc.Used
	}
	return n
}

// EventRing is how many events berthd keeps in memory.
const EventRing = eventlog.Ring

// emit records an event and fans it out. Called with b.mu held. A watcher
// too slow to keep up is cut off rather than allowed to stall scheduling;
// it reconnects with Since and loses nothing still in the ring.
func (b *Broker) emit(e proto.Event) {
	e.At, e.Card = b.now(), b.cfg.Card
	b.cfg.Events.Emit(e)
}

// Note records an event raised outside the tick cycle (the alert layer)
// and fans it out like any other. The caller must not hold b.mu.
func (b *Broker) Note(e proto.Event) {
	b.mu.Lock()
	b.emit(e)
	b.mu.Unlock()
}

// Events returns the events after since, and, if watch, a channel of every
// later one plus a func to stop watching. The channel closes if the watcher
// falls more than 256 events behind.
func (b *Broker) Events(since uint64, watch bool) ([]proto.Event, <-chan proto.Event, func()) {
	return b.cfg.Events.Events(since, watch)
}

// order is the next number in the node's arrival sequence (Config.Seq).
func (b *Broker) order() uint64 {
	return b.cfg.Seq.Add(1)
}

// now is the broker's clock. It reads the pinned b.nowFn in tests, and the
// wall clock otherwise, so a test can replay a coarse clock quantum.
func (b *Broker) now() time.Time {
	if b.nowFn != nil {
		return b.nowFn()
	}
	return time.Now()
}

func New(cfg Config, probe gpu.Probe, tree procs.Tree) *Broker {
	if cfg.Events == nil {
		cfg.Events = eventlog.New()
	}
	if cfg.IDs == nil {
		cfg.IDs = &atomic.Uint64{}
	}
	if cfg.Seq == nil {
		cfg.Seq = &atomic.Uint64{}
	}
	if cfg.APUHeadroom == 0 {
		cfg.APUHeadroom = 2 * gpu.GiB
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 2 * time.Second
	}
	if cfg.ReleaseGrace <= 0 {
		cfg.ReleaseGrace = 30 * time.Second
	}
	if cfg.DefaultWait <= 0 {
		cfg.DefaultWait = 120 * time.Second
	}
	if cfg.ReattachWindow <= 0 {
		cfg.ReattachWindow = 15 * time.Second
	}
	if cfg.ProcTable == nil {
		cfg.ProcTable = procs.List
	}
	if cfg.MemAvailable == nil {
		cfg.MemAvailable = func() uint64 { return host.MemAvailable("") }
	}
	if cfg.OOMScoreAdj == nil {
		cfg.OOMScoreAdj = setOOMScoreAdj
	}
	if cfg.ScopeMem == nil {
		cfg.ScopeMem = procs.ScopeMem
	}
	if cfg.MemPressure == nil {
		cfg.MemPressure = func() float64 {
			p, _ := host.MemPressure("")
			return p
		}
	}
	if cfg.ParkFloor == 0 {
		// The park margin's default (4 GiB) plus the gateway headroom
		// floor's default (2 GiB); the daemon wiring passes the real
		// figures when they differ.
		cfg.ParkFloor = 6 << 30
	}
	if cfg.ParkTTL == 0 {
		cfg.ParkTTL = 30 * time.Minute
	}
	if cfg.ParkResidualMax == 0 {
		cfg.ParkResidualMax = 2 << 30
	}
	if cfg.ParkPressure == 0 {
		cfg.ParkPressure = 10.0
	}
	if cfg.Containers == nil {
		cfg.Containers = procs.Container
	}
	if cfg.Scopes == nil {
		cfg.Scopes = procs.Scope
	}
	if cfg.ContainerName == nil {
		cfg.ContainerName = containerNameCLI
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	// Read the run records now, not on the first Tick: a request that
	// lands before then must already see engines due to re-attach.
	var rs []runs.Record
	if cfg.RunsDir != "" {
		rs = runs.List(cfg.RunsDir, tree.StartTime)
	}
	counters := proto.Counters{Since: time.Now()}
	if cfg.CountersFile != "" {
		switch c, err := loadCounters(cfg.CountersFile); {
		case err == nil:
			counters = c
			log.Info("collisions board restored", "file", cfg.CountersFile, "since", c.Since.Format(time.RFC3339), "collisions_avoided", c.CollisionsAvoided)
		case !errors.Is(err, fs.ErrNotExist):
			log.Warn("collisions board not restored; starting at zero", "file", cfg.CountersFile, "err", err)
		}
	}
	use := usage{}
	if cfg.UsageFile != "" {
		if u, err := loadUsage(cfg.UsageFile); err == nil {
			use = u
		} else if !errors.Is(err, fs.ErrNotExist) {
			log.Warn("engine usage not restored; the default ranking starts empty", "file", cfg.UsageFile, "err", err)
		}
	}
	foots := footprints{}
	if cfg.FootprintFile != "" {
		if f, err := loadFootprints(cfg.FootprintFile); err == nil {
			foots = f
		} else if !errors.Is(err, fs.ErrNotExist) {
			log.Warn("engine footprints not restored; the estimates start empty", "file", cfg.FootprintFile, "err", err)
		}
	}
	return &Broker{
		cfg: cfg, probe: probe, tree: tree, log: log, runs: rs,
		cardAddr:       cfg.CardAddr,
		leases:         map[string]*lease{},
		squatters:      map[ident]*squatter{},
		containerNames: map[string]string{},
		containerAsked: map[string]bool{},
		comfyPoked:     map[string]time.Time{},
		counters:       counters,
		saved:          counters,
		verdicts:       map[lossID]verdict{},
		batches:        map[string]*batch{},
		usage:          use,
		footprints:     foots,
		started:        time.Now(),
	}
}

// Run reads the card every Poll until ctx ends.
func (b *Broker) Run(ctx context.Context) {
	t := time.NewTicker(b.cfg.Poll)
	defer t.Stop()
	defer b.persist() // counts made after the last tick
	defer b.persistFootprints()
	defer func() { b.persistUsage(b.now(), true) }()
	for {
		b.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick reads the card once, attributes every process, and reschedules.
func (b *Broker) Tick(ctx context.Context) {
	defer b.persist() // after the unlock below; also saves counts made between ticks
	defer b.persistFootprints()
	defer func() { b.persistUsage(b.now(), false) }()
	read := b.reads.Add(1)
	b.mu.Lock()
	held := b.vfioHold()
	b.mu.Unlock()
	if p, ok := b.probe.(gpu.Pauser); ok {
		// A probe that keeps nvidia-smi running would hold the card open
		// through the driver switch, so it stops for the whole hold.
		p.Pause(held != nil)
	}
	var snap gpu.Snapshot
	var err error
	if held == nil {
		// While a VFIO hold is granted the operator is switching the card,
		// and the probe opens the device; it does not run at all.
		snap, err = b.probe.Read(ctx)
		if err == nil {
			for _, p := range snap.Procs {
				if start := b.tree.StartTime(p.PID); p.Start != 0 && start != 0 && start != p.Start {
					err = fmt.Errorf("%w: pid %d changed identity after GPU scan", gpu.ErrUnsafeRead, p.PID)
					break
				}
			}
		}
	}
	var rs []runs.Record
	if b.cfg.RunsDir != "" {
		rs = runs.List(b.cfg.RunsDir, b.tree.StartTime)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	defer func() { b.cfg.Ledger.Set(b.cfg.Card, b.parkTotals()) }() // runs before the unlock
	now := b.now()
	b.runs = rs
	b.accountUsage(now)
	b.pruneVerdicts(now)
	b.pruneBatches(now)
	if held != nil {
		// The switch is berthd's to watch, not to touch: read the driver
		// from sysfs, grant nothing, keep the hold HOT.
		b.holdTick()
		return
	}
	if err == nil && snap.Guarded && (snap.At.IsZero() || snap.MaxAge <= 0 || now.Sub(snap.At) > snap.MaxAge) {
		err = fmt.Errorf("%w: GPU sample is stale", gpu.ErrUnsafeRead)
	}
	if err != nil {
		if d := b.vfioBound(); d != "" {
			// The card is in a VM, switched by hand: no probe-failed
			// warning, the card state says it instead.
			b.setCard(proto.CardPassthrough, d)
			b.schedule(now)
			return
		}
		if b.probeErr == nil {
			b.log.Warn("gpu probe failed", "err", err, "admission_blocked", b.snap.Guarded || errors.Is(err, gpu.ErrUnsafeRead))
			b.emit(proto.Event{Kind: proto.EvProbeFailed, Detail: err.Error()})
		}
		b.probeErr = err
		b.schedule(now)
		return
	}
	if b.probeErr != nil {
		b.log.Info("gpu probe recovered")
		b.emit(proto.Event{Kind: proto.EvProbeRecovered})
	}
	b.probeErr = nil
	if a := gpu.SysfsAddr(gpu.BusID(snap)); a != "" {
		b.cardAddr = a
	}
	if b.cardState != "" {
		// The probe answers again, so the card is back; the driver it reads
		// now is the one the returned event names.
		b.setCard("", gpu.DriverFor(b.cardAddr))
	}
	b.noteStranded(snap, now)
	b.snap = snap
	b.recordDescendants()
	b.refreshScopes()

	present := map[ident]bool{}
	claimed := map[ident]claimedProc{}
	b.retainUnobserved(snap.Unobserved, present, claimed)
	for _, p := range snap.Procs {
		id := b.identify(p.PID)
		if p.Start != 0 {
			id = ident{pid: p.PID, start: p.Start}
		}
		present[id] = true
		scope := b.scopeOf(p.PID)
		if l := b.owner(id, p, scope); l != nil {
			if l.state != active && l.state != draining && b.leftBehind(p.PID) {
				// A released lease keeps blocking while its processes hold
				// memory, unless a run record says they were left behind on
				// purpose (a keep-up drain): those processes fall through to
				// the unprotected-run listing and no longer hold the card.
				delete(l.gpu, id)
			} else {
				l.gpu[id] = p
				if scope != "" && l.scope == scope {
					// In the lease's scope but never recorded: a child that
					// escaped the tree before any tick. Record it now, so
					// reclaim and the stuck report name it exactly like a
					// recorded descendant.
					l.desc[id] = struct{}{}
				}
				l.peak = max(l.peak, l.used())
				if s, ok := b.squatters[id]; ok {
					b.reportGone(s)
				}
				continue
			}
		}
		if b.allowed(p.Name) {
			continue
		}
		if name := b.trackedBy(p.PID); name != "" {
			claimed[id] = claimedProc{claim: name, proc: p}
			if _, ok := b.squatters[id]; ok {
				// Seen before the watcher's first scan named it: it was never a stowaway.
				delete(b.squatters, id)
				b.log.Info("squatter is claimed", "pid", p.PID, "name", p.Name, "claim", name)
			}
			continue
		}
		if s, ok := b.squatters[id]; ok {
			s.proc = p
			continue
		}
		run := b.runFor(p.PID)
		if run != nil && b.dueToReattach(*run, now) {
			// Its berth run is about to re-attach it; it is not a squatter.
			continue
		}
		s := &squatter{id: id, proc: p, seen: now}
		wrapper := ""
		if run != nil && run.Unprotected() {
			// Only a run that says its engine is unleased is the squatter's
			// owner. A leased run's stray process is not evidence that its
			// berth run failed to re-attach.
			s.run = run.Engine
			wrapper = run.WrapperState(b.tree.StartTime)
		}
		if cid := b.containerOf(p.PID); cid != "" {
			s.container = cid
			id := id
			b.containerLabel(cid, func(name string) {
				if s, ok := b.squatters[id]; ok && s.container == cid {
					s.containerName = name
				}
			})
		}
		b.squatters[id] = s
		detail := p.Name
		if s.container != "" {
			detail += fmt.Sprintf(" in container %s", short(s.container))
			if s.containerName != "" {
				detail += " (" + s.containerName + ")"
			}
		}
		b.log.Warn("squatter: GPU memory held without a lease", "pid", p.PID, "name", p.Name, "mib", p.Used/gpu.MiB, "gtt_mib", p.GTT/gpu.MiB, "unprotected_run", s.run, "berth_run", wrapper, "container", short(s.container))
		b.counters.SquattersCaught++
		b.emit(proto.Event{Kind: proto.EvSquatter, PID: p.PID, Bytes: p.Used, Engine: s.run, Detail: detail})
		if b.cfg.Reporter != nil {
			b.cfg.Reporter.Squatter(true, b.cfg.Card, p)
		}
	}
	for id, s := range b.squatters {
		if !present[id] {
			b.reportGone(s)
		}
	}
	for key, l := range b.leases {
		for id, p := range l.gpu {
			// A releasing lease lets go of the WSL VM's row: the VM outlives
			// the containers, so the row would hold the lease forever, and as
			// a stowaway it still counts against the card.
			if !present[id] || ((l.state == releasing || l.state == stuck) && isWSLVM(p.Name)) {
				delete(l.gpu, id)
			}
		}
		if l.state == releasing || l.state == stuck {
			if len(l.gpu) == 0 && read > l.releasedRead && b.driverReleased(l) {
				// Only a tick whose card read started after the release frees
				// the lease: an earlier read knows nothing about a process that
				// appeared after it. Read order, not the clock, decides.
				b.log.Info("lease freed", "lease", key, "engine", l.engine)
				b.counters.VRAMHandedOff += l.peak
				b.foldFootprint(l, now)
				b.foldRAMPeak(l)
				b.emit(proto.Event{Kind: proto.EvFreed, Lease: key, Engine: l.engine, Bytes: l.peak})
				b.lendFreed(l) // a holder lending to this lease takes its memory back now
				b.noteUnlisted(l, now)
				delete(b.leases, key)
			} else if l.state == releasing && now.Sub(l.released) > b.cfg.ReleaseGrace {
				// Never grant on process exit alone: the lease keeps blocking
				// until the card shows its memory gone, and waiters are told why.
				l.state = stuck
				b.log.Warn("lease stuck: memory release not confirmed", "lease", key, "engine", l.engine, "holding", b.guardedDetail(l))
				b.counters.StuckCaught++
				b.emit(proto.Event{Kind: proto.EvStuck, Lease: key, Engine: l.engine, Bytes: l.used(), Detail: b.guardedDetail(l)})
			}
			continue
		}
		// The remaining granted leases (active, draining, parking, parked)
		// get the reaper's pass: a run whose attached process is gone gives
		// its lease back without the wrapper's disconnect. One the reaper
		// released is on its way out, so it skips the park tick.
		b.reapAttached(key, l, now)
		switch l.state {
		case parking:
			b.parkingTick(key, l, now, read)
		case parked:
			b.parkedTick(key, l, now)
		}
		// A lending holder stays active, so its lend is watched here: the
		// card read that confirms the memory free, and the grace after which
		// the waiter falls back to park or drain.
		b.lendTick(key, l, now, read)
		b.measureRAM(l)
	}
	b.claimed = claimed
	b.noteServed()
	b.closeWindows(now)
	b.closeForDowntime(now)
	b.evictParked(now)
	b.warnReattachLapsed(now)
	b.schedule(now)
}

// warnReattachLapsed says once, when the restart window ends, how many runs
// that ran under the last daemon still have not re-attached. Their engines
// are on record as unprotected; without the line, the expiry was silent.
// Called with b.mu held, from Tick.
func (b *Broker) warnReattachLapsed(now time.Time) {
	if b.reattachLapsed || now.Sub(b.started) < b.cfg.ReattachWindow {
		return
	}
	b.reattachLapsed = true
	due := 0
	for _, r := range b.runs {
		if b.pendingReattach(r) {
			due++
		}
	}
	if due == 0 {
		return
	}
	b.log.Warn("re-attach window lapsed with runs still due", "runs", due,
		"window", b.cfg.ReattachWindow.Round(time.Second))
}

// identify gives a GPU process its identity. A process that has exited
// while the driver still lists its memory has no /proc entry and no start
// time; it is still the process already recorded under that PID, and its
// memory still counts until the driver lets go.
func (b *Broker) identify(pid int) ident {
	if st := b.tree.StartTime(pid); st != 0 {
		return ident{pid, st}
	}
	for _, l := range b.leases {
		for id := range l.gpu {
			if id.pid == pid {
				return id
			}
		}
	}
	for id := range b.squatters {
		if id.pid == pid {
			return id
		}
	}
	return ident{pid, 0}
}

func (b *Broker) reportGone(s *squatter) {
	delete(b.squatters, s.id)
	b.log.Info("squatter gone", "pid", s.proc.PID, "name", s.proc.Name)
	b.emit(proto.Event{Kind: proto.EvSquatterGone, PID: s.proc.PID, Bytes: s.proc.Used, Detail: s.proc.Name})
	if b.cfg.Reporter != nil {
		b.cfg.Reporter.Squatter(false, b.cfg.Card, s.proc)
	}
}

// owner finds the lease a GPU process belongs to: one it was already
// attributed to, else a recorded descendant of an attached lease, else a
// scope the lease recorded, else a lease that names its container, else the
// WSL VM row of the one container lease on the card, else the lease whose
// wrapped engine it descends from. The engine's PID only counts while its
// start time still matches, so a reused PID never inherits a lease. An empty
// scope never matches an empty one.
func (b *Broker) owner(id ident, p gpu.Proc, scope string) *lease {
	container := b.containerOf(p.PID)
	for _, l := range b.leases {
		if _, ok := l.gpu[id]; ok {
			return l
		}
	}
	for _, l := range b.leases {
		if _, ok := l.desc[id]; ok {
			return l
		}
	}
	if l := b.scopeLease(scope); l != nil {
		return l
	}
	if container != "" {
		for _, l := range b.leases {
			if l.ownsNew() && l.hasContainer(container) {
				return l
			}
		}
	}
	if l := b.wslVMLease(p.Name); l != nil {
		return l
	}
	for _, l := range b.leases {
		if l.ownsNew() && l.pid > 0 &&
			b.tree.StartTime(l.pid) == l.pidStart && procs.DescendsFrom(b.tree, id.pid, l.pid) {
			return l
		}
	}
	return nil
}

// ownsNew is whether a GPU process the lease has not recorded yet can be
// its own: a lease on the card, parked ones included, whose engine keeps
// running (a re-attach starts with no processes recorded).
func (l *lease) ownsNew() bool {
	switch l.state {
	case active, draining, parking, parked, releasing:
		return true
	}
	return false
}

// runFor finds the unprotected run a process descends from, if any.
func (b *Broker) runFor(pid int) *runs.Record {
	for i, r := range b.runs {
		if procs.DescendsFrom(b.tree, pid, r.PID) {
			return &b.runs[i]
		}
	}
	return nil
}

// pendingReattach is true for a run that ran under the last daemon and has
// no lease here yet, whether or not the restart window still holds grants.
func (b *Broker) pendingReattach(r runs.Record) bool {
	if r.Reason == runs.ReasonKeepUp {
		// A keep-up drain left the server up with its models unloaded: the
		// card is free on purpose, so the record holds nothing.
		return false
	}
	for _, l := range b.leases {
		if l.pid == r.PID && l.pidStart == r.Start {
			return false
		}
	}
	return true
}

// dueToReattach is true for a run that may still hold the card from the
// last daemon: it has no lease here, and either the re-attach window is open
// or it is a training, whose card is its own until it returns. Every record
// counts, not only one whose berth run has already noticed the lost socket:
// the record is written when the engine starts, so a run that is slow to
// notice cannot hide its engine from a fresh daemon (#354).
func (b *Broker) dueToReattach(r runs.Record, now time.Time) bool {
	if !b.pendingReattach(r) {
		return false
	}
	// A training waits as long as its process lives: the card is its own
	// until it comes back, however long the restart took.
	if !r.Training && now.Sub(b.started) >= b.cfg.ReattachWindow {
		return false
	}
	return true
}

// reattaching counts the runs dueToReattach.
func (b *Broker) reattaching(now time.Time) int {
	n := 0
	for _, r := range b.runs {
		if b.dueToReattach(r, now) {
			n++
		}
	}
	return n
}

// leftBehind is true for a process whose record says its engine runs
// without a lease (a keep-up drain, or a run that lost its daemon). A
// record with no reason belongs to a run whose lease is live; its processes
// keep blocking until the driver shows the memory free.
func (b *Broker) leftBehind(pid int) bool {
	r := b.runFor(pid)
	return r != nil && r.Unprotected()
}

func holding(l *lease) string {
	parts := make([]string, 0, len(l.gpu))
	for _, p := range l.gpu {
		part := fmt.Sprintf("pid %d (%s) %d MiB", p.PID, p.Name, p.Used/gpu.MiB)
		if p.GTT > 0 {
			part += fmt.Sprintf(" + %d MiB GTT", p.GTT/gpu.MiB)
		}
		parts = append(parts, part)
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

func (b *Broker) allowed(name string) bool {
	for _, a := range b.cfg.Allow {
		if a != "" && strings.Contains(name, a) {
			return true
		}
	}
	return false
}

// schedule grants whatever fits, in priority then arrival order, and asks
// holders to drain for the first waiter that does not fit. Nobody behind a
// blocked waiter jumps it, so a big request is not starved by small ones.
func (b *Broker) schedule(now time.Time) {
	b.applyBookings(now)
	b.ageWaiters(now)
	if b.cardState != "" {
		// The card does not serve the node, so nothing new is granted, and
		// every waiter reads the same reason. The VFIO hold itself keeps
		// the card.
		b.notifyWait(b.queue, b.cardWhy())
		return
	}
	if why := b.observationWait(now); why != "" {
		b.notifyWait(b.queue, why)
		return
	}
	b.sortQueueAt(now)
	// A waiter outside its window waits on its hours, not on the card, so it
	// steps out of line until they open and holds up nobody behind it.
	var later []*lease
	b.queue = slices.DeleteFunc(b.queue, func(w *lease) bool {
		if w.window.Contains(now) {
			return false
		}
		later = append(later, w)
		return true
	})
	defer func() { b.queue = append(b.queue, later...) }()
	for _, w := range later {
		b.setWait(w, fmt.Sprintf("outside its window %s; opens in %s", w.window, opensIn(w.window.Opens(now))))
	}
	for i := 0; i < len(b.queue); {
		w := b.queue[i]
		// A fresh daemon does not yet know what engines that ran under the
		// last one hold; granting now could put a second engine on a card
		// that is already full. The Tick after the window lifts this.
		if n := b.reattaching(now); n > 0 {
			b.notifyWait(b.queue, fmt.Sprintf("berthd restarted; waiting up to %s for %d running engine(s) to re-attach",
				(b.cfg.ReattachWindow-now.Sub(b.started)).Round(time.Second), n))
			return
		}
		ok, reason, victims := b.evaluate(w, now)
		if ok && b.snap.APU {
			if why := b.apuAdmissionWait(); why != "" {
				ok, reason = false, why
			}
		}
		if ok && w.gang != nil {
			// A share of a lease on several cards fits here. It takes
			// nothing until every card fits; its gang grants them all
			// at once. Until then it keeps its place at the head.
			b.setWait(w, fmt.Sprintf("fits on %s; waiting for its other cards", b.cfg.Card))
			others := slices.DeleteFunc(slices.Clone(b.queue), func(q *lease) bool { return q == w })
			b.notifyWait(others, fmt.Sprintf("next in line: %s waits for its other cards", w.engine))
			w.gang.poke()
			return
		}
		if ok {
			b.grant(w, now)
			continue
		}
		b.tightenDraining(w)
		if w.aged && len(victims) == 0 {
			// An aged batch waiter can reach a head no drain helps: a
			// foreground, hold, pinned or training holder blocks it, or
			// nothing it drains would fit it. Aging changes the order
			// only, so a waiter behind it that does fit still runs.
			b.setWait(w, reason)
			i++
			continue
		}
		for _, v := range victims {
			var maxWait time.Duration
			if b.cfg.PreemptAfter > 0 && w.prio > v.prio {
				maxWait = b.cfg.PreemptAfter
			}
			b.drain(v, fmt.Sprintf("%s (%s) needs the card", w.engine, w.prio), maxWait)
		}
		b.notifyWait(b.queue, reason)
		return
	}
}

// Drain is a request to give the card back. Reason is what the holder and
// the event stream read: the waiter that needs the card, or the window that
// closed. MaxWait, when positive, bounds the runner's wait at a request
// boundary: the broker sets it only when a strictly higher-priority waiter
// preempts the holder, so a batch job that never idles cannot keep the card.
type Drain struct {
	Reason  string
	MaxWait time.Duration
}

func (d Drain) String() string { return d.Reason }

// beginDrain remembers whether a refusal should leave this engine parked.
// The runner has not woken it by refusing to stop it. b.mu must be held.
func (l *lease) beginDrain() {
	l.drainFromPark = l.state == parked
	l.state = draining
}

// coolingDown is whether the runner refused this lease's drain and the
// pause before the next ask has not ended. b.mu must be held.
func (l *lease) coolingDown(now time.Time) bool {
	return (l.state == active || l.state == parked) && l.drainRetryAt.After(now)
}

// drain asks a holder to give the card back: its runner hears OpDrain with
// why and stops the engine at the boundary it names (a slot, a job), never
// mid-request. why is what the holder and the event stream read, so it names
// what asked: the waiter that needs the card, or the window that closed.
// maxWait bounds the boundary wait; 0 leaves it to the runner's drain_max.
// Called with b.mu held.
func (b *Broker) drain(l *lease, why string, maxWait time.Duration) {
	if l.coolingDown(b.now()) {
		// The runner refused the last ask: leave the engine alone until
		// the pause ends, so a boundary that stays unreadable cannot
		// spin the drain loop.
		return
	}
	l.beginDrain()
	l.drainMax = maxWait
	// Its memory goes with the drain: an open lend is dropped, and
	// never asked back, since the borrower still holds it (rule 2).
	b.clearLend(l, "it is draining")
	l.sendDrain(Drain{Reason: why, MaxWait: maxWait})
	b.log.Info("draining", "lease", l.id, "engine", l.engine, "why", why)
	b.counters.Drains++
	b.emit(proto.Event{Kind: proto.EvDraining, Lease: l.id, Engine: l.engine, Detail: why})
}

// tightenDraining sends a tighter ceiling to every holder already draining
// for a waiter w of a strictly higher class. A drain that started without a
// ceiling (a closed window, an equal-priority handoff) would otherwise wait
// at its boundary forever. The drain is not started again: only its ceiling
// changes, so the event stream and the drain count keep their first entry.
// Called with b.mu held.
func (b *Broker) tightenDraining(w *lease) {
	if b.cfg.PreemptAfter <= 0 {
		return
	}
	for _, h := range b.holders() {
		if h == w || h.state != draining || w.prio <= h.prio {
			continue
		}
		if h.drainMax > 0 && h.drainMax <= b.cfg.PreemptAfter {
			continue
		}
		h.drainMax = b.cfg.PreemptAfter
		h.sendDrain(Drain{Reason: fmt.Sprintf("%s (%s) needs the card", w.engine, w.prio), MaxWait: b.cfg.PreemptAfter})
		b.log.Info("tightened a drain ceiling", "lease", h.id, "engine", h.engine,
			"ceiling", b.cfg.PreemptAfter, "why", w.engine)
	}
}

// sendDrain hands the runner a Drain, replacing one it has not read yet so a
// later, tighter ceiling is never dropped. A drain already read cannot be
// taken back; the runner tightens the one it is running from the new one.
// Called with b.mu held.
func (l *lease) sendDrain(d Drain) {
	select {
	case l.drainCh <- d:
		return
	default:
	}
	select {
	case <-l.drainCh:
	default:
	}
	l.drainCh <- d
}

// grant gives the card to w, a waiter at the head of the queue. b.mu must be
// held.
func (b *Broker) grant(w *lease, now time.Time) {
	b.queue = slices.DeleteFunc(b.queue, func(q *lease) bool { return q == w })
	w.lostTo = nil
	w.state = active
	w.granted = now
	w.grantedN = b.order()
	// A parked engine can be granted the card again. Only readings
	// since this grant count toward its minimum turn.
	w.unused, w.served = false, false
	w.waitTurnPoll = w.resumed && b.cfg.BusySince == nil
	w.releaseBaseline = b.snap.Baseline()
	w.releaseGTTBaseline = b.snap.GTTBaseline()
	w.contested = b.squatBytes()
	w.contestedGTT = b.squatGTTBytes()
	b.leases[w.id] = w
	beside := w.beside
	w.beside = ""
	if w.resumed {
		w.resumed = false
		// A resume is a one-shot signal per grant, and a lease can
		// cycle park and resume many times: never close the
		// channel, and never double-send.
		select {
		case w.resumeCh <- struct{}{}:
		default:
		}
	} else {
		close(w.grantCh)
	}
	if beside != "" {
		b.log.Info("granted beside parked", "lease", w.id, "engine", w.engine, "beside", beside)
	}
	if w.contested > 0 || w.contestedGTT > 0 {
		b.log.Warn("granted on a contested card", "lease", w.id, "squatters_mib", w.contested/gpu.MiB, "squatters_gtt_mib", w.contestedGTT/gpu.MiB)
		b.counters.ContestedGrants++
	}
	if w.lastWait != "" {
		b.counters.CollisionsAvoided++
	}
	detail := fmt.Sprintf("waited %s", now.Sub(w.arrived).Round(time.Millisecond))
	if beside != "" {
		detail += "; " + beside
	}
	if w.sized != "" {
		detail += "; " + w.sized
	}
	b.emit(proto.Event{Kind: proto.EvGranted, Lease: w.id, Engine: w.engine, Bytes: w.contested, Detail: detail})
	b.log.Info("granted", "lease", w.id, "engine", w.engine, "priority", w.prio, "needs_mib", w.needs/gpu.MiB, "waited", now.Sub(w.arrived).Round(time.Millisecond))
}

// sortQueue orders the waiters: higher priority first, then the operator's
// latest bump (berth queue bump), then by arrival on the node. b.mu must be
// held.
func (b *Broker) sortQueue() {
	b.sortQueueAt(b.now())
}

func (b *Broker) sortQueueAt(now time.Time) {
	sort.SliceStable(b.queue, func(i, j int) bool {
		if ri, rj := b.inRun(b.queue[i], now), b.inRun(b.queue[j], now); ri != rj {
			return ri
		}
		if pi, pj := b.queue[i].effectivePrio(), b.queue[j].effectivePrio(); pi != pj {
			return pi > pj
		}
		if b.queue[i].bumpedN != b.queue[j].bumpedN {
			return b.queue[i].bumpedN > b.queue[j].bumpedN
		}
		return b.queue[i].arrivedN < b.queue[j].arrivedN
	})
}

func (b *Broker) setWait(w *lease, reason string) {
	if reason == w.lastWait {
		return
	}
	w.lastWait = reason
	b.emit(proto.Event{Kind: proto.EvWaiting, Lease: w.id, Engine: w.engine, Detail: reason})
	select {
	case w.waitCh <- reason:
	default:
	}
}

// budget is what a holder counts against the card: the card's ceiling if it
// asked for the whole card or machine (baseline and reserve aside),
// else whichever is larger of what it asked for and what it
// holds, less the memory a confirmed lend gave to a borrower.
func (b *Broker) budget(l *lease) uint64 {
	if l.state == parking || l.state == parked || l.awaitingGrant() {
		// A parked engine cannot load anything more; what it counts for
		// is the residual it still measures on the card, never promised
		// free until the driver shows it gone. A resumed lease that is
		// still waiting for its grant is that same engine one step later:
		// its weights have not come back onto the card yet.
		return l.used()
	}
	var held uint64
	if l.needs == 0 || l.wholeMachine {
		held = b.ceiling()
	} else {
		held = max(l.needs, l.used())
	}
	if l.lend == lent {
		// A confirmed lend is memory the engine handed to a borrower and
		// cannot use until it takes it back (docs/design.md rule 2), so it
		// stops counting here. What the driver still measures under this
		// holder always counts: an estimate never frees more than a reading.
		return max(l.used(), sat(held, l.lentBytes))
	}
	return held
}

// ceiling is what the card can ever hand out to leases: its total minus the
// reserve floor and the memory no lease can give up (driver baseline,
// squatters, track claims).
func (b *Broker) ceiling() uint64 {
	return sat(b.snap.Total, b.cfg.Reserve+b.snap.Baseline()+b.squatBytes()+b.claimedBytes())
}

func (b *Broker) holders() []*lease {
	hs := make([]*lease, 0, len(b.leases))
	for _, l := range b.leases {
		hs = append(hs, l)
	}
	sort.Slice(hs, func(i, j int) bool {
		if hs[i].prio != hs[j].prio {
			return hs[i].prio < hs[j].prio
		}
		return hs[i].grantedN < hs[j].grantedN
	})
	return hs
}

func describe(ls []*lease) string {
	names := make([]string, len(ls))
	for i, l := range ls {
		if l.state == stuck {
			names[i] = fmt.Sprintf("%s [%s, stuck: %s still held after release]", l.engine, l.prio, holding(l))
			continue
		}
		pin := ""
		if l.pinned {
			pin = ", pinned"
		}
		names[i] = fmt.Sprintf("%s [%s%s, %s]", l.engine, l.prio, pin, l.state)
	}
	return strings.Join(names, ", ")
}

// squatBytes is the squatter total admission counts: the sum of the
// per-process readings, capped by what the card can really hand squatters
// (boundSquat). The per-squatter entries in status and events keep the raw
// readings; only the total that drives decisions is bounded.
func (b *Broker) squatBytes() uint64 {
	var n uint64
	for _, s := range b.squatters {
		n += s.proc.Used
	}
	return b.boundSquat(n)
}

// ownSquat names the squatters that are an unleased run of engine itself,
// the one wait that cannot end by waiting (#300), or "" when there are none.
func (b *Broker) ownSquat(engine string) string {
	var n uint64
	var pids []int
	var notes []string
	for _, s := range b.squatters {
		if s.run != engine {
			continue
		}
		n += s.proc.Used
		pids = append(pids, s.proc.PID)
		if r := b.runFor(s.proc.PID); r != nil {
			if note := wrapperNote(*r, b.tree.StartTime); note != "" && !slices.Contains(notes, note) {
				notes = append(notes, note)
			}
		}
	}
	if len(pids) == 0 {
		return ""
	}
	slices.Sort(pids)
	slices.Sort(notes)
	ids := make([]string, len(pids))
	for i, p := range pids {
		ids[i] = strconv.Itoa(p)
	}
	out := fmt.Sprintf(", %d MiB of that is an unleased %s (pid %s)", n/gpu.MiB, engine, strings.Join(ids, ", "))
	if len(notes) > 0 {
		out += "; " + strings.Join(notes, "; ")
	}
	return out
}

// wrapperNote says whether the berth run that recorded r can still
// re-attach its engine, "" when the record does not name it.
func wrapperNote(r runs.Record, start func(int) uint64) string {
	switch r.WrapperState(start) {
	case "alive":
		return fmt.Sprintf("its berth run (pid %d) is alive and has not re-attached", r.Wrapper)
	case "exited":
		return fmt.Sprintf("its berth run (pid %d) has exited; the same berth run command takes it over", r.Wrapper)
	}
	return ""
}

// boundSquat caps the squatter sum at the card's used figure. Per-process
// readings can overcount: on Windows the counter reports a process's
// committed reservation, which the driver can list far above what the card
// actually uses, so the SUM can exceed the card's used memory (issue #103)
// and block every sized admission forever. Used memory minus the baseline
// and the bytes the card's processes under leases and claims really hold
// is all any squatter can hold, so the sum is capped there. A zero used
// figure is unknown: the raw sum stands, as before.
func (b *Broker) boundSquat(sum uint64) uint64 {
	if b.snap.Used == 0 {
		return sum
	}
	bound := sat(b.snap.Used, b.snap.Baseline()+b.leaseBytes()+b.claimedBytes())
	if sum <= bound {
		b.squatClamped = false
		return sum
	}
	if !b.squatClamped {
		b.squatClamped = true
		b.log.Info("squatter readings exceed the card's used memory; counting the card's figure",
			"sum_mib", sum/gpu.MiB, "bound_mib", bound/gpu.MiB)
	}
	return bound
}

// leaseBytes is the card memory the processes under leases really hold:
// each lease's per-process readings, not its needs budget, so the cap keeps
// real lease memory out of a squatter's possible share of the card.
func (b *Broker) leaseBytes() uint64 {
	var n uint64
	for _, l := range b.leases {
		n += l.used()
	}
	return n
}

// cardBudget is one schedule/evaluate pass's view of the card: what the
// card holds in total, what is already spoken for, and what is left for
// the waiter's needs. evaluate branches on this, not on scattered uint64s.
type cardBudget struct {
	total    uint64
	reserve  uint64
	baseline uint64
	squat    uint64
	claimed  uint64 // card memory under track claims: real, never drained, never a stowaway
	held     uint64
}

// ceiling is what the card can ever hand out: the total minus everything
// no lease can give up (the reserve floor, driver baseline, squatters).
// avail is what is free for a new grant right now.
func (c cardBudget) ceiling() uint64 { return sat(c.total, c.reserve+c.baseline+c.squat+c.claimed) }
func (c cardBudget) avail() uint64   { return sat(c.ceiling(), c.held) }

// wholeCardFloor is the free memory a whole-card request needs when
// unleased work occupies the card. Guarded devices have their own rules.
func (b *Broker) wholeCardFloor() uint64 {
	if b.snap.Total == 0 || b.snap.Guarded {
		return 0
	}
	return max(b.cfg.Reserve, 512*gpu.MiB)
}

// wholeCardWait checks unleased work just before a whole-card grant.
// A small park can stay on the card, but the engine still needs the
// same free memory as it would with no leases (#389).
func (b *Broker) wholeCardWait(w *lease, squat uint64, now time.Time) string {
	if w.needs != 0 && !w.wholeMachine {
		return ""
	}
	if n, engines := b.comfySquat(squat); n > 0 {
		b.comfyPoke(now, engines)
		return fmt.Sprintf("waiting for ComfyUI to free its models (%d MiB squatted)", n/gpu.MiB)
	}
	if squat > 0 && b.snap.Free < b.wholeCardFloor() {
		return fmt.Sprintf("whole card needed; %d MiB free, squatters hold %d MiB",
			b.snap.Free/gpu.MiB, squat/gpu.MiB) + b.ownSquat(w.engine)
	}
	return ""
}

// evaluate decides whether w fits now. If not, it returns why and which
// holders to drain; no victims means draining would not help, so w waits.
func (b *Broker) evaluate(w *lease, now time.Time) (bool, string, []*lease) {
	wp := w.effectivePrio()
	if b.cordoned && wp != Hold {
		return false, "the card is cordoned; berth uncordon lets new work in", nil
	}
	if d, ok := proto.BookingAt(b.bookings, proto.BookDown, "", now); ok && wp != Hold && !w.training {
		return false, downWhy(d), nil
	}
	if !w.window.Contains(now) {
		// Its own hours decide this waiter alone: no holder is a victim,
		// because nothing it drains would put it inside its window.
		return false, fmt.Sprintf("outside its window %s; opens in %s", w.window, opensIn(w.window.Opens(now))), nil
	}
	// A resumed lease is still in b.leases while it waits: its own
	// residual is the copy it comes back to, never a holder it waits on.
	hs := slices.DeleteFunc(b.holders(), func(h *lease) bool { return h == w })
	budget := cardBudget{
		total:    b.snap.Total,
		reserve:  b.cfg.Reserve,
		baseline: b.snap.Baseline(),
		squat:    b.squatBytes(),
		claimed:  b.claimedBytes(),
	}
	for _, h := range hs {
		budget.held += b.budget(h)
	}
	if len(hs) == 0 {
		// Nobody holds a lease, so draining helps nothing and there
		// are no victims: a sized request that does not fit the
		// unleased remainder waits head-of-queue (nobody jumps a
		// blocked waiter) until the driver shows the memory free.
		// A configured ComfyUI squatting the card is the one squatter
		// that can hand memory back on request: ask it to unload its
		// models (its own /free, applied at its job boundary) and wait
		// for the memory, instead of granting a load onto weights that
		// can only die.
		if w.needs > 0 && budget.avail() < w.needs {
			reason := fmt.Sprintf("needs %d MiB; at most %d MiB can be freed",
				w.needs/gpu.MiB, budget.avail()/gpu.MiB)
			if budget.squat > 0 {
				reason += fmt.Sprintf("; squatters hold %d MiB", budget.squat/gpu.MiB) + b.ownSquat(w.engine)
			}
			if budget.claimed > 0 {
				reason += fmt.Sprintf("; claims hold %d MiB", budget.claimed/gpu.MiB)
			}
			if comfyBytes, comfy := b.comfySquat(budget.squat); comfyBytes > 0 {
				b.comfyPoke(now, comfy)
				reason += "; asked ComfyUI to free its models"
			}
			return false, reason, nil
		}
		if why := b.wholeCardWait(w, budget.squat, now); why != "" {
			return false, why, nil
		}
		if b.snap.Guarded && w.needs > 0 && sat(b.snap.Free, b.cfg.Reserve) < w.needs {
			return false, "waiting for driver-confirmed free VRAM", nil
		}
		return true, "", nil
	}
	exclusive := w.wholeMachine || w.needs == 0 || b.snap.Total == 0

	var blockers, pending, drainable, ranked, warm []*lease
	var keptWhy, rankedWhy string
	choices := make(map[*lease]juggle)
	for _, h := range hs {
		switch {
		case h.state == parked || h.awaitingGrant():
			warm = append(warm, h)
		case h.state != active:
			// Draining, releasing, stuck, and parking: a parking engine is
			// still moving its weights off the card, so the waiter waits
			// for it to become parked (or fall back to a drain); evicting
			// it mid-park would throw the park away.
			pending = append(pending, h)
		case h.coolingDown(now):
			// A drain the runner refused: the engine keeps the card. Ask
			// again once the pause ends instead of hammering the boundary.
			keptWhy = fmt.Sprintf("%s keeps the card after a refused drain; asking again in %s",
				h.engine, h.drainRetryAt.Sub(now).Round(time.Second))
		case h.pinned || h.prio > wp, wp != Hold && b.inRun(h, now) && !b.inRun(w, now):
			blockers = append(blockers, h)
		case wp != Hold && b.inTurn(h, now):
			// A minimum turn: the holder keeps the card until its turn
			// ends, whatever the waiter's priority; only a hold (a game,
			// a call, the operator's own berth hold) takes it out before.
			keptWhy = h.turnWhy(now)
			continue
		case wp != Hold && b.inBatch(h, w):
			k, bt := b.batchOf(h)
			keptWhy = batchWhy(k, bt)
			continue
		case h.prio == wp && (!b.inRun(w, now) || b.inRun(h, now)):
			// A tie is the holder's, unless it is the waiter's booked turn.
			if keep, why := b.keeps(h, w, now, choices); keep {
				if _, contest := choices[h]; contest {
					ranked, rankedWhy = append(ranked, h), why
				} else {
					keptWhy = why
				}
				continue
			}
			drainable = append(drainable, h)
		default:
			drainable = append(drainable, h)
		}
	}

	if exclusive {
		if len(blockers) > 0 {
			return false, "held by " + describe(blockers), nil
		}
		if keptWhy != "" {
			return false, keptWhy, nil
		}
		if len(ranked) > 0 {
			b.recordJuggles(w, now, choices, ranked)
			return false, rankedWhy, nil
		}
		if len(drainable) > 0 {
			b.recordJuggles(w, now, choices, drainable)
			return false, "draining " + describe(drainable), drainable
		}
		if len(pending) > 0 {
			return false, "waiting for " + describe(pending) + " to free memory", nil
		}
		// A parked engine's residual is small enough to build a load
		// beside: when the parked leases together keep no more than
		// ParkResidualMax on the card, the whole card is granted beside
		// them, and the grant event names what it sits next to. A
		// whole-machine waiter evicts them all instead.
		var residual uint64
		for _, p := range warm {
			residual += p.used()
		}
		// A waiter that has held more than the card keeps beside the
		// residual would fail to load there, so the residual must go.
		need := b.hotPeak(w.engine)
		besideOK := func(left uint64) bool {
			return left <= b.cfg.ParkResidualMax && !w.wholeMachine && (need == 0 || need+left+besideHeadroom <= b.ceiling())
		}
		if len(warm) > 0 && besideOK(residual) {
			if why := b.wholeCardWait(w, budget.squat, now); why != "" {
				return false, why, nil
			}
			w.beside = besideLine(warm, residual)
			return true, "", nil
		}
		// Otherwise the parked leases give way first, least recently
		// parked first, and the waiter is told to wait while they stop.
		if len(warm) > 0 {
			var victims []*lease
			var evicted uint64
			for _, p := range sortParked(warm) {
				if besideOK(residual - evicted) {
					break
				}
				victims = append(victims, p)
				evicted += p.used()
			}
			keepWarm := subtract(warm, victims)
			reason := "evicting parked " + describe(victims)
			if len(keepWarm) > 0 {
				reason += "; keeping parked " + describe(keepWarm)
			}
			return false, reason, victims
		}
		// (unreachable: the buckets above partition the holders, so one
		// of them is non-empty whenever a holder exists)
		return false, "waiting for " + describe(pending) + " to free memory", nil
	}

	squat := budget.squat
	avail := budget.avail()
	if avail >= w.needs {
		if b.snap.Guarded && sat(b.snap.Free, b.cfg.Reserve) < w.needs {
			return false, "waiting for driver-confirmed free VRAM", nil
		}
		return true, "", nil
	}
	var leaving uint64
	for _, h := range pending {
		leaving += b.budget(h)
	}
	// Memory of a process that just ended is on its way back too, although
	// the driver's total still counts it. Draining a holder for it would stop
	// an engine this waiter does not need (#397).
	stranded := b.strandedBytes()
	leaving += stranded
	if avail+leaving >= w.needs {
		if len(pending) == 0 {
			return false, fmt.Sprintf("waiting for the driver to free %d MiB of an ended process", stranded/gpu.MiB), nil
		}
		return false, "waiting for " + describe(pending) + " to free memory", nil
	}
	// Making room step 3 (docs/design.md): before a park or a drain, a holder
	// that can give the shortfall keeps serving beside the waiter. Only the
	// holders a drain would be allowed to take are asked, so priorities,
	// holds, turns and juggles still decide whether this holder gives room at
	// all; the lend only decides how.
	if why, wait := b.lendRoom(w, budget, drainable, now); wait {
		return false, why, nil
	}
	var victims []*lease
	freed := avail + leaving
	for _, h := range drainable {
		victims = append(victims, h)
		freed += b.budget(h)
		if freed >= w.needs {
			b.recordJuggles(w, now, choices, victims)
			return false, "draining " + describe(victims), victims
		}
	}
	reason := fmt.Sprintf("needs %d MiB; at most %d MiB can be freed", w.needs/gpu.MiB, freed/gpu.MiB)
	if len(blockers) > 0 {
		reason += "; held by " + describe(blockers)
	}
	if keptWhy != "" {
		reason += "; " + keptWhy
	}
	// A ranking has not stopped a drain if the waiter would still be
	// short even with all the equal-priority models out of its way.
	for _, h := range ranked {
		freed += b.budget(h)
		if freed >= w.needs {
			b.recordJuggles(w, now, choices, ranked)
			reason += "; " + rankedWhy
			break
		}
	}
	if squat > 0 {
		reason += fmt.Sprintf("; squatters hold %d MiB", squat/gpu.MiB) + b.ownSquat(w.engine)
	}
	if budget.claimed > 0 {
		reason += fmt.Sprintf("; claims hold %d MiB", budget.claimed/gpu.MiB)
	}
	return false, reason, nil
}

func sat(a, b uint64) uint64 {
	if b >= a {
		return 0
	}
	return a - b
}

// Lease is a granted berth.
type Lease struct {
	b *Broker
	l *lease
}

func (l *Lease) ID() string { return l.l.id }

// Drains delivers the reason when the broker wants the berth back, and the
// boundary ceiling a higher-priority preempt puts on it.
func (l *Lease) Drains() <-chan Drain { return l.l.drainCh }

// DrainRefused is the runner's answer when its drain stopped at a boundary
// it could not prove safe. The engine keeps its lease, active or parked,
// and the scheduler asks again after drainRetryPause.
func (l *Lease) DrainRefused(why string) {
	b := l.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if l.l.state != draining {
		return
	}
	l.l.state = active
	if l.l.drainFromPark {
		l.l.state = parked
		l.l.drainFromPark = false
	}
	l.l.stopRequested = false
	l.l.drainMax = 0
	l.l.drainRetryAt = b.now().Add(drainRetryPause)
	b.log.Warn("drain refused", "lease", l.l.id, "engine", l.l.engine, "reason", why)
	b.emit(proto.Event{Kind: proto.EvDrainRefused, Lease: l.l.id, Engine: l.l.engine, Detail: why})
	if l.l.wakeReady {
		b.reportAwake(l.l)
	}
	b.notifyWait(b.queue, fmt.Sprintf("%s keeps the card after a refused drain", l.l.engine))
	b.schedule(b.now())
}

// Contested is how many bytes squatters held on the card at grant time.
// Report-only means the grant still happens; it must not happen silently.
func (l *Lease) Contested() uint64 {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	return l.l.contested
}

// ContestedGTT is unleased APU shared-RAM usage at grant, separate from VRAM.
func (l *Lease) ContestedGTT() uint64 {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	return l.l.contestedGTT
}

// Attach records the engine holding the berth, by PID plus start time.
// Its Berth scope is read on the next tick, not here: systemd-run moves
// itself into the scope only after a round trip to the user manager, so
// at attach the engine still sits in its wrapper's cgroup.
func (l *Lease) Attach(pid int) {
	start := l.b.tree.StartTime(pid)
	l.b.mu.Lock()
	l.l.pid, l.l.pidStart = pid, start
	l.l.scope = ""
	l.b.mu.Unlock()
}

// reapAttached is the second, connection-independent signal that a run has
// ended: the wrapper's disconnect is the first, and it is the one that never
// arrives when the run's whole process tree is killed out from under it.
// The broker asks the process table itself. The attached process must have
// been seen gone on two consecutive ticks, so a pid lookup hiccup on one
// tick cannot free a live lease; a PID the kernel reused (same number, new
// start time) counts as gone. A lease that names a container is left alone
// (its processes belong to the container, not the PID), and so is one the
// card still counts a process under or that has a live descendant: its
// memory is not shown gone. The release then runs exactly as the wrapper's
// would. Nothing here signals a process. Called with b.mu held, from Tick.
func (b *Broker) reapAttached(key string, l *lease, now time.Time) {
	if l.pid == 0 || l.pidStart == 0 {
		l.goneTicks = 0
		return
	}
	if b.tree.StartTime(l.pid) == l.pidStart {
		l.goneTicks = 0
		return
	}
	l.goneTicks++
	if l.goneTicks < 2 || len(l.containers) != 0 || len(l.gpu) != 0 || len(l.desc) != 0 {
		return
	}
	b.log.Warn("attached process is gone; releasing the lease", "lease", key, "engine", l.engine, "pid", l.pid)
	b.emit(proto.Event{Kind: proto.EvOrphaned, Lease: key, Engine: l.engine, PID: l.pid, Detail: "attached process is gone"})
	l.goneTicks = 0
	b.beginRelease(l, now, true)
}

// beginRelease takes a granted lease off the grant path: releasing waits for
// a tick whose card read happened after now to show none of its processes.
// A lease that never recorded anything (no attached wrapper, nothing on the
// card, no container named) has nothing that could turn up later, and goes
// at once. announce keeps abandon quiet, as it has always been.
func (b *Broker) beginRelease(x *lease, now time.Time, announce bool) {
	// A resumed lease waits in the queue while it is still a lease; once
	// released it must never be granted.
	b.queue = slices.DeleteFunc(b.queue, func(q *lease) bool { return q == x })
	// A released holder's memory goes with it: an open lend is dropped, and
	// the engine is asked to take the memory back when it has a ticket.
	b.clearLend(x, "it released")
	if x.wakeID != 0 {
		b.refuseWake(x, x.engine+" was released before the wake completed")
	}
	x.state = releasing
	x.released = now
	x.releasedRead = b.reads.Load()
	nothing := x.pid == 0 && len(x.gpu) == 0 && len(x.containers) == 0 && len(x.desc) == 0
	if !announce {
		if nothing {
			delete(b.leases, x.id)
		}
		return
	}
	b.log.Info("released", "lease", x.id, "engine", x.engine, "held", now.Sub(x.granted).Round(time.Second))
	b.emit(proto.Event{Kind: proto.EvReleased, Lease: x.id, Engine: x.engine, Bytes: x.used()})
	if nothing {
		b.counters.VRAMHandedOff += x.peak
		b.emit(proto.Event{Kind: proto.EvFreed, Lease: x.id, Engine: x.engine, Bytes: x.peak})
		b.lendFreed(x)
		delete(b.leases, x.id)
	}
}

// Release gives the berth back. Its memory stays counted until the card
// shows its processes gone, or ReleaseGrace passes.
func (l *Lease) Release() {
	b := l.b
	b.mu.Lock()
	defer b.mu.Unlock()
	x, ok := b.leases[l.l.id]
	if !ok || x.state == releasing || x.state == stuck {
		return
	}
	b.beginRelease(x, b.now(), true)
	b.schedule(b.now())
}

// Reattach leases the card again to an engine that started under berth run
// and outlived its daemon. It is already on the card, so it is granted at
// once rather than queued; the identity check (PID plus start time) is what
// keeps a stranger from claiming the lease. A run that never had a lease
// (no berthd answered when it started) has only its word that it is on the
// card, so the card decides: IsNotYet marks a refusal to ask again after.
// A run names what its engine was
// in the middle of: parked weights, or an open lend with its ticket and
// bytes (Request.LendID), and the lease takes that state up.
func (b *Broker) Reattach(r Request, pid int, start uint64) (*Lease, error) {
	return b.reattach(fmt.Sprintf("%s-%d", r.Engine, b.cfg.IDs.Add(1)), r, pid, start)
}

// reattach is Reattach under a lease ID the caller picked.
func (b *Broker) reattach(id string, r Request, pid int, start uint64) (_ *Lease, err error) {
	r = r.asTraining()
	defer func() {
		if err != nil && !IsNotYet(err) {
			b.log.Warn("re-attach refused", "engine", r.Engine, "pid", pid, "reason", err)
		}
	}()
	if pid <= 0 || start == 0 || b.tree.StartTime(pid) != start {
		return nil, fmt.Errorf("%w: pid %d is not the process that started as %s", ErrRefused, pid, r.Engine)
	}
	scope, _ := b.cfg.Scopes(pid)
	unproven := b.neverLeased(r, pid, start)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.snap.APU && r.Needs > 0 {
		return nil, fmt.Errorf("%w: APU requires an exclusive lease; omit needs-mib", ErrRefused)
	}
	// left is the lease this engine had under a berth run that went away
	// while the engine kept running. Nobody holds it any more, and it cannot
	// free: the engine still has the memory.
	var left *lease
	for _, l := range b.leases {
		if l.pid != pid || l.pidStart != start {
			continue
		}
		if l.state != releasing && l.state != stuck {
			return nil, fmt.Errorf("%w: pid %d already holds %s", ErrRefused, pid, l.id)
		}
		left = l
	}
	if unproven {
		if why := b.offCard(r, pid); why != "" {
			b.logNotYet(r.Engine, pid, why)
			return nil, fmt.Errorf("%w: %w", ErrRefused, notYet(why))
		}
	}
	delete(b.refusedYet, pid)
	now := b.now()
	r.Needs, _ = b.learnSize(r)
	l := newLease(id, r, now)
	l.arrivedN = b.order()
	l.containers = containerSet(r.Containers)
	l.state, l.reattach = active, true
	l.pid, l.pidStart = pid, start
	l.scope = scope
	l.granted = now.Add(-max(r.Held, 0))
	l.grantedN = b.order()
	l.releaseBaseline = b.snap.Baseline()
	l.releaseGTTBaseline = b.snap.GTTBaseline()
	detail := l.prio.String()
	if r.Parked {
		l.state = parked
		l.parkedAt = now
		l.parkedN = b.order()
		detail += ", parked"
	}
	if r.LendID != "" {
		// The lend was confirmed under the old daemon; this one takes up
		// the same state with no borrower, so the take-back waits on the
		// card having room (lendTick, case lent).
		l.lend, l.lentID, l.lentBytes = lent, r.LendID, r.LentBytes
		detail += ", lent"
	}
	if left != nil {
		// The same processes, so the same evidence and the same baseline.
		l.gpu, l.desc, l.peak = left.gpu, left.desc, left.peak
		l.releaseBaseline, l.releaseGTTBaseline = left.releaseBaseline, left.releaseGTTBaseline
		delete(b.leases, left.id)
		detail += ", takes over " + left.id
	}
	close(l.grantCh)
	b.leases[l.id] = l
	b.log.Info("reattached", "lease", l.id, "engine", l.engine, "priority", l.prio, "pid", pid, "parked", r.Parked, "lending", l.lend.String())
	b.emit(proto.Event{Kind: proto.EvReattached, Lease: l.id, Engine: l.engine, PID: pid, Detail: detail})
	b.schedule(now)
	return &Lease{b: b, l: l}, nil
}

// ErrRefused wraps every reason Acquire gives up.
var ErrRefused = errors.New("refused")

// notFound is an answer that this card has no such engine or lease, as
// opposed to one it has but cannot act on. A node with several cards asks
// each in turn and takes the first that is not notFound (IsNotFound).
type notFound string

func (e notFound) Error() string { return string(e) }

// EventLog is the event stream this broker writes to, and IDs the counter its
// lease numbers come from: the node's when it was built with them.
func (b *Broker) EventLog() *eventlog.Log { return b.cfg.Events }

// IDs is the counter this broker's lease numbers come from.
func (b *Broker) IDs() *atomic.Uint64 { return b.cfg.IDs }

// IsNotFound is whether err says the card has no such engine or lease.
func IsNotFound(err error) bool {
	var nf notFound
	return errors.As(err, &nf)
}

// waitFor is how long a request waits for its grant. A negative wait has no
// deadline: the waiter stays queued until it gets the card, its context is
// cancelled, or the daemon exits.
func (b *Broker) waitFor(r Request) time.Duration {
	switch {
	case r.Training:
		// A training waits for the card however long the run before it
		// takes: the next one queues, it never dies.
		return -1
	case r.Wait != 0:
		return r.Wait
	case r.Window.Set():
		// Its window is the wait the operator chose: a run started at noon
		// for a night window waits for the night.
		return -1
	default:
		return b.cfg.DefaultWait
	}
}

// Acquire queues for a berth and blocks until it is granted, ctx ends, or
// the wait runs out. onWait hears each new reason for waiting.
func (b *Broker) Acquire(ctx context.Context, r Request, onWait func(string)) (*Lease, error) {
	r = r.asTraining()
	b.mu.Lock()
	if err := b.refuse(r); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	var sized string
	r.Needs, sized = b.learnSize(r)
	l := newLease(fmt.Sprintf("%s-%d", r.Engine, b.cfg.IDs.Add(1)), r, b.now())
	l.arrivedN, l.sized = b.order(), sized
	b.queue = append(b.queue, l)
	b.log.Info("acquire", "lease", l.id, "engine", l.engine, "priority", l.prio, "needs_mib", l.needs/gpu.MiB)
	b.emit(proto.Event{Kind: proto.EvRequested, Lease: l.id, Engine: l.engine, Bytes: l.needs, Detail: l.prio.String()})
	if l.training {
		b.lockOut(l)
	}
	b.schedule(b.now())
	pending := l.state == waiting
	b.mu.Unlock()

	// onWait can block on a slow client. Release the queue position
	// even while the server is writing a wait notification.
	if pending {
		if wait := b.waitFor(r); wait > 0 {
			timer := time.AfterFunc(wait, func() {
				b.withdraw(l, fmt.Sprintf("gave up after %s", wait))
			})
			defer timer.Stop()
		}
		if onWait != nil && ctx.Done() != nil {
			stop := context.AfterFunc(ctx, func() { b.withdraw(l, ctx.Err().Error()) })
			defer stop()
		}
	}
	for {
		select {
		case <-l.grantCh:
			return &Lease{b: b, l: l}, nil
		case reason := <-l.waitCh:
			if onWait != nil {
				onWait(reason)
			}
		case <-ctx.Done():
			return nil, b.abandon(l, ctx.Err().Error())
		case why := <-l.lockCh:
			return nil, b.abandon(l, why)
		}
	}
}

// withdraw only takes the original wait out of the queue. If a grant
// landed first, keep it, even if the lease has since parked and queued a wake.
func (b *Broker) withdraw(l *lease, why string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := slices.Index(b.queue, l)
	if i < 0 || l.awaitingGrant() {
		return
	}
	b.queue = slices.Delete(b.queue, i, i+1)
	b.refuseQueued(l, why)
	b.schedule(b.now())
}

// asTraining is r as a training lease takes the card: a pinned hold on the
// whole card, held to no hours and no turn. Any other request is r.
func (r Request) asTraining() Request {
	if !r.Training {
		return r
	}
	r.Priority, r.Pinned = Hold, true
	r.Needs, r.LearnSize = 0, false
	r.Window, r.MinTurn = proto.Window{}, 0
	return r
}

// training is the training lease that locks this card, holding it or
// waiting for it, nil when none does. b.mu must be held.
func (b *Broker) training() *lease {
	for _, l := range b.leases {
		if l.training {
			return l
		}
	}
	for _, l := range b.queue {
		if l.training {
			return l
		}
	}
	return nil
}

// lockedBy names the training that locks this card: a training lease, or a
// training run of the last daemon that has not re-attached yet. "" when
// none does. b.mu must be held.
func (b *Broker) lockedBy(now time.Time) string {
	if t := b.training(); t != nil {
		return t.engine
	}
	for _, r := range b.runs {
		if r.Training && b.dueToReattach(r, now) {
			return r.Engine
		}
	}
	return ""
}

// lockedFor is the refusal a request that is not a training gets while
// the training engine locks the card.
func (b *Broker) lockedFor(engine string) string {
	card := b.cfg.Card
	if card == "" {
		card = "the card"
	}
	return fmt.Sprintf("%s is locked for training by %s; try again after it finishes", card, engine)
}

// lockOut refuses every waiter on the card that is not a training, as a
// training arrives. b.mu must be held.
func (b *Broker) lockOut(t *lease) {
	why := b.lockedFor(t.engine)
	b.queue = slices.DeleteFunc(b.queue, func(w *lease) bool {
		if w.training {
			return false
		}
		b.refuseQueued(w, why)
		return true
	})
}

// refuseQueued handles a waiter removed under b.mu. Acquire can still be
// reporting a wait, so leaving removal to it could let a grant slip in.
func (b *Broker) refuseQueued(w *lease, why string) {
	b.dropLend(w, "left the queue")
	if w.awaitingGrant() {
		// A wake has no Acquire to hear the refusal. Keep the original
		// park and its expiry. Only a fresh resume can wake the runner.
		w.state, w.resumed, w.lastWait = parked, false, ""
		b.oomFirst(w)
		b.refuseWake(w, why)
		return
	}
	select {
	case w.lockCh <- why:
	default:
	}
}

// refuse is why r can never be granted on this card, nil when it can be.
// b.mu must be held.
func (b *Broker) refuse(r Request) error {
	why := ""
	lock := b.lockedBy(b.now())
	switch limit := sat(b.snap.Total, b.cfg.Reserve); {
	case lock != "" && !r.Training:
		why = b.lockedFor(lock)
	case b.snap.APU && r.Needs > 0:
		why = "APU requires an exclusive lease; omit needs-mib (VRAM and GTT are separate pools)"
	case r.Needs > 0 && b.snap.Total > 0 && r.Needs > limit:
		// A request bigger than the card can never fit, and would block
		// the queue behind it until it timed out.
		why = fmt.Sprintf("%s needs %d MiB; the card can never give more than %d MiB", r.Engine, r.Needs/gpu.MiB, limit/gpu.MiB)
	default:
		return nil
	}
	b.counters.Refused++
	b.emit(proto.Event{Kind: proto.EvRefused, Engine: r.Engine, Bytes: r.Needs, Detail: why})
	return fmt.Errorf("%w: %s", ErrRefused, why)
}

// abandon takes a waiter out of the queue, unless it was granted in the
// meantime, in which case the grant is handed straight back.
func (b *Broker) abandon(l *lease, why string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, q := range b.queue {
		if q == l {
			b.queue = append(b.queue[:i], b.queue[i+1:]...)
			break
		}
	}
	// A waiter that leaves the queue never gets the lend, so the holder that
	// was asked (or has already given the memory) takes it back.
	b.dropLend(l, "it gave up waiting")
	if l.state != waiting {
		b.beginRelease(l, b.now(), false)
	}
	b.schedule(b.now())
	if l.lastWait != "" {
		why += ": " + l.lastWait
	}
	b.log.Warn("refused", "lease", l.id, "engine", l.engine, "reason", why)
	b.counters.Refused++
	b.emit(proto.Event{Kind: proto.EvRefused, Lease: l.id, Engine: l.engine, Detail: why})
	return fmt.Errorf("%w: %s", ErrRefused, why)
}

// Cordon stops new grants on the card but holds (on), or lets them in again
// (off). Holders keep the card; a cordon drains nothing. A change goes on
// the event stream, and an uncordon schedules the queue at once.
func (b *Broker) Cordon(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cordoned == on {
		return
	}
	b.cordoned = on
	kind := proto.EvUncordoned
	if on {
		kind = proto.EvCordoned
	}
	b.log.Info("cordon", "card", b.cfg.Card, "on", on)
	b.emit(proto.Event{Kind: kind})
	b.schedule(b.now())
}

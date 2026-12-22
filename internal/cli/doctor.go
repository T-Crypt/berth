// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/engines"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/redact"
	"github.com/T-Crypt/berth/internal/suite"
	"github.com/T-Crypt/berth/internal/sysd"
)

// The results a check can have. Only checkFail and checkUnknown change the
// exit code.
const (
	checkOK      = "ok"
	checkWarn    = "warn"    // works, and is likely not what you want
	checkFail    = "fail"    // a fault
	checkUnknown = "unknown" // the check could not run, so nothing is known
	checkSkip    = "skip"    // nothing to check on this machine
)

// doctorTimeout bounds one check that waits on another program. Windows takes
// 2 s to report a closed port, and localhost is two dials.
const doctorTimeout = 5 * time.Second

// doctorCheck is one line of the result. People paste it into public issues,
// so Detail never carries a name, a path, a key or another machine's
// address: an engine is engine[N], as berth config check numbers it.
type doctorCheck struct {
	Name   string `json:"name" yaml:"name"`
	Status string `json:"status" yaml:"status"`
	Detail string `json:"detail" yaml:"detail"`
	Next   string `json:"next,omitempty" yaml:"next,omitempty"` // what to do about it
}

// doctorDoc is what `berth doctor --format json|yaml` prints.
type doctorDoc struct {
	Status   string        `json:"status" yaml:"status"` // ok | failed | incomplete
	Version  string        `json:"version" yaml:"version"`
	Platform string        `json:"platform" yaml:"platform"`
	Checks   []doctorCheck `json:"checks" yaml:"checks"`
}

type doctorView struct{ doc doctorDoc }

func (v doctorView) Data() any { return v.doc }

func (v doctorView) Human(c *Context, ok bool) error {
	c.Printf("berth doctor: berth %s, %s\n", v.doc.Version, v.doc.Platform)
	mark := map[string]string{
		checkOK:      c.Style.OK("[OK]     "),
		checkWarn:    c.Style.Warn("[WARN]   "),
		checkFail:    c.Style.Err("[FAIL]   "),
		checkUnknown: c.Style.Warn("[UNKNOWN]"),
		checkSkip:    c.Style.Dim("[SKIP]   "),
	}
	for _, k := range v.doc.Checks {
		c.Printf("%s %s: %s\n", mark[k.Status], k.Name, k.Detail)
		if k.Next != "" {
			c.Printf("          next: %s\n", k.Next)
		}
	}
	return nil
}

// count is how many checks ended in status.
func (d doctorDoc) count(status string) int {
	n := 0
	for _, k := range d.Checks {
		if k.Status == status {
			n++
		}
	}
	return n
}

// failure is the command's verdict: a fault is exit 1. With no fault, a
// check that could not run is exit 2, since the setup is not proven sound.
func (d doctorDoc) failure() *Error {
	if n := d.count(checkFail); n > 0 {
		return Failf("%d of %d checks failed", n, len(d.Checks))
	}
	if n := d.count(checkUnknown); n > 0 {
		return Systemf("%d of %d checks could not run", n, len(d.Checks))
	}
	return nil
}

// doctorSystem is what the checks read from the machine, so a test can stand
// in a machine of its own. Nothing in it writes.
type doctorSystem struct {
	goos    string
	cards   func(context.Context) ([]gpu.Device, error)
	read    func(ctx context.Context, index int) (gpu.Snapshot, error)
	inVM    func() bool // a card is bound to vfio-pci
	nodes   func(amd bool) (found, blocked int)
	scope   func() bool
	cgroup2 func() bool
	service serviceOps
}

var doctorMachine = func() doctorSystem {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return doctorSystem{
		goos: runtime.GOOS,
		cards: func(ctx context.Context) ([]gpu.Device, error) {
			return gpu.List(ctx, gpu.Options{Log: log})
		},
		read: func(ctx context.Context, index int) (gpu.Snapshot, error) {
			probe, err := gpu.Open(gpu.Options{Index: index, Log: log})
			if err != nil {
				return gpu.Snapshot{}, err
			}
			return probe.Read(ctx)
		},
		inVM:    func() bool { return gpu.FindVFIOCard() != "" },
		nodes:   deviceNodes,
		scope:   sysd.ScopeReady,
		cgroup2: cgroup2,
		service: liveServiceOps(),
	}
}

// diagnosis is one run of the checks and what they read on the way, which
// berth report writes out.
type diagnosis struct {
	doc    doctorDoc
	cfg    config.Config
	cfgErr error
	status *proto.Status // nil when berthd did not answer

	sys   doctorSystem
	names *redact.Names
	units map[string]serviceUnit
}

func (d *diagnosis) add(name, status, detail, next string) {
	d.doc.Checks = append(d.doc.Checks, doctorCheck{Name: name, Status: status, Detail: detail, Next: next})
}

// diagnose runs every check. None of them stops another.
func diagnose(ctx context.Context, c *Context, cfgPath, sock string) *diagnosis {
	d := &diagnosis{sys: doctorMachine(), names: redact.NewNames(config.Config{}, nil, nil), units: map[string]serviceUnit{},
		doc: doctorDoc{Version: redact.Version(c.Version), Platform: runtime.GOOS + "/" + runtime.GOARCH}}
	svcCtx, cancel := context.WithTimeout(ctx, 2*doctorTimeout)
	defer cancel()
	// A machine with no service manager to ask has no installed units.
	if doc, e := serviceStatus(svcCtx, d.sys.service, allUnits()); e == nil {
		for _, u := range doc.Units {
			d.units[u.Unit] = u
		}
	}
	d.config(cfgPath, configFrom(c))
	d.daemon(sock)
	d.leases()
	d.cards(ctx)
	d.systemd()
	d.cgroups()
	d.listeners(ctx)
	d.engines(ctx)
	switch e := d.doc.failure(); {
	case e == nil:
		d.doc.Status = "ok"
	case e.Code == ExitFail:
		d.doc.Status = "failed"
	default:
		d.doc.Status = "incomplete"
	}
	return d
}

// configFrom says where the config path came from, in place of the path.
func configFrom(c *Context) string {
	switch {
	case c.Changed("config"):
		return "from --config"
	case os.Getenv("BERTH_CONFIG") != "":
		return "from $BERTH_CONFIG"
	}
	return "default path"
}

func (d *diagnosis) config(path, from string) {
	const next = "run berth config check: it prints each problem in full, private values included"
	where := "berth.toml (" + from + ")"
	_, statErr := os.Stat(path)
	missing := errors.Is(statErr, os.ErrNotExist)
	if missing && from != "default path" {
		d.cfgErr = statErr
		d.add("config", checkFail, where+" does not exist", "correct the path, or leave it out to use the default one")
		return
	}
	cfg, warns, err := suite.Merged(path)
	d.cfg = cfg
	if errors.Is(err, os.ErrPermission) {
		d.cfgErr = err
		d.add("config", checkUnknown, where+" cannot be read by this user", "run berth doctor as the user that owns it")
		return
	}
	if err != nil {
		d.cfgErr = err
		text := strings.TrimPrefix(strings.TrimPrefix(err.Error(), path+": "), suite.SuitePath(path)+": ")
		var problems []string
		for _, line := range strings.Split(text, "\n") {
			problems = append(problems, d.names.Text(line))
		}
		d.add("config", checkFail, where+" does not load: "+strings.Join(problems, "; "), next)
		return
	}
	d.names = redact.NewNames(cfg, nil, nil)
	if missing {
		where = "no berth.toml, so berth uses its defaults"
	}
	detail := fmt.Sprintf("%s, %d engine%s", where, len(cfg.Engine), plural(len(cfg.Engine)))
	if len(warns) == 0 {
		d.add("config", checkOK, detail, "")
		return
	}
	for _, w := range warns {
		detail += "; " + d.names.Text(w.Key) + ": " + d.names.Text(w.Message)
	}
	d.add("config", checkWarn, detail, next)
}

func (d *diagnosis) daemon(sock string) {
	st, why := contractStatus(sock)
	d.status = st
	if st == nil && (strings.Contains(why, "permission denied") || strings.Contains(why, "access permissions")) {
		d.add("daemon", checkUnknown, "this user may not open berthd's socket", "run berth doctor as the user that runs berthd")
		return
	}
	if st == nil {
		next := "run berth daemon, or berth service install to start it at every login"
		switch u := d.units["berthd"]; {
		case u.Running:
			next = "the berthd service runs but its socket does not answer here: compare $BERTH_SOCKET and $XDG_RUNTIME_DIR with the service's"
		case u.Installed && d.sys.goos == "linux":
			next = "run systemctl --user restart berthd, then journalctl --user -u berthd for the reason it stopped"
		case u.Installed:
			next = `start the \Berth\berthd task in Task Scheduler, then read its log (berth service status names it)`
		}
		d.add("daemon", checkFail, "not running: "+d.names.Text(why), next)
		return
	}
	version := redact.Version(st.Version)
	if st.API != proto.APIVersion || st.Version != "" && version != d.doc.Version {
		d.add("daemon", checkWarn, fmt.Sprintf("berthd %s (api %d) answers, and this berth is %s (api %d)", version, st.API, d.doc.Version, proto.APIVersion),
			"restart berthd so both run the same version")
		return
	}
	d.add("daemon", checkOK, fmt.Sprintf("berthd %s answers (api %d)", version, st.API), "")
}

// leases is what berthd itself reports as wrong on its cards.
func (d *diagnosis) leases() {
	st := d.status
	if st == nil {
		d.add("leases", checkUnknown, "needs a running daemon that answers this user", "fix the daemon check first")
		return
	}
	names := redact.NewNames(d.cfg, st, nil)
	probe := st.ProbeErr
	for _, g := range st.GPUs {
		if probe == "" && g.ProbeErr != "" {
			probe = g.ProbeErr
		}
	}
	if probe != "" {
		d.add("leases", checkFail, "berthd cannot read its card: "+names.Text(probe), "run nvidia-smi on this machine; berthd grants again once the driver answers")
		return
	}
	stuck := 0
	for _, l := range st.Leases {
		if l.State == "stuck" {
			stuck++
		}
	}
	detail := fmt.Sprintf("%d held, %d waiting", len(st.Leases), len(st.Waiting))
	switch {
	case stuck > 0:
		d.add("leases", checkFail, fmt.Sprintf("%s, %d stuck: the engine ended and its memory did not leave the card", detail, stuck),
			"run berth reclaim, which lists the processes that hold it")
	case len(st.Squatters) > 0:
		d.add("leases", checkWarn, fmt.Sprintf("%s; %d stowaway%s hold%s card memory without a lease", detail, len(st.Squatters), plural(len(st.Squatters)), verbS(len(st.Squatters))),
			"run berth status to see them, and start engines through berth run or the gateway")
	default:
		d.add("leases", checkOK, detail, "")
	}
}

// verbS is the s a verb needs beside a count of one.
func verbS(n int) string {
	if n == 1 {
		return "s"
	}
	return ""
}

// cards checks the driver, then the permissions on the nodes of the cards it
// found. A card that is in a VM, or on its way, is left alone: opening the
// driver could hold the switch up.
func (d *diagnosis) cards(ctx context.Context) {
	away := d.sys.inVM()
	if d.status != nil {
		away = away || d.status.Passthrough != nil
		for _, g := range d.status.GPUs {
			away = away || g.Passthrough != nil
		}
	}
	if away {
		d.add("driver", checkSkip, "a card is in a VM or on its way there, so the driver was not asked", "")
		d.add("permissions", checkSkip, "a card is in a VM or on its way there", "")
		return
	}
	amd, ok := d.driver(ctx)
	d.access(amd, ok)
}

// driver reads every card as berthd does. It reports whether the cards are
// AMD's and whether they could be read.
func (d *diagnosis) driver(ctx context.Context) (amd, ok bool) {
	const next = "run nvidia-smi (NVIDIA) or check that amdgpu is loaded (AMD), and install or reload the driver if it fails"
	devs, err := d.sys.cards(ctx)
	if err == nil && len(devs) == 0 {
		err = errors.New("no card found")
	}
	if err != nil {
		d.add("driver", checkFail, d.names.Text(err.Error()), next)
		return false, false
	}
	var found []string
	hidden := 0
	for _, dev := range devs {
		snap, err := d.sys.read(ctx, dev.Index)
		if err != nil {
			d.add("driver", checkFail, fmt.Sprintf("gpu%d: %s", dev.Index, d.names.Text(err.Error())), next)
			return false, false
		}
		amd = amd || snap.Guarded
		hidden += len(snap.Unobserved)
		found = append(found, fmt.Sprintf("gpu%d %s, %d of %d MiB free", dev.Index, redact.GPUName(dev.Name), snap.Free/gpu.MiB, snap.Total/gpu.MiB))
	}
	detail := strings.Join(found, "; ")
	if hidden > 0 {
		d.add("driver", checkWarn, fmt.Sprintf("%s; %d process%s of yours hide%s how much memory they hold", detail, hidden, pluralES(hidden), verbS(hidden)),
			"run berthd as the user that starts the engines, outside a sandbox that hides /proc")
		return amd, true
	}
	d.add("driver", checkOK, detail, "")
	return amd, true
}

func pluralES(n int) string {
	if n == 1 {
		return ""
	}
	return "es"
}

// access is whether this user may open the cards' device nodes.
func (d *diagnosis) access(amd, driverOK bool) {
	if d.sys.goos != "linux" {
		d.add("permissions", checkSkip, "Linux only: there are no device nodes to check here", "")
		return
	}
	// After a failed read the NVIDIA nodes still tell: a user who may not
	// open them is one cause of the failure.
	found, blocked := d.sys.nodes(amd)
	switch {
	case found == 0 && !driverOK:
		d.add("permissions", checkUnknown, "no card was read, so its device nodes are unknown", "fix the driver check first")
	case found == 0:
		d.add("permissions", checkSkip, "the driver has no device nodes here, as under WSL", "")
	case blocked > 0 && amd:
		d.add("permissions", checkFail, fmt.Sprintf("you cannot open %d of the card's %d device nodes", blocked, found),
			"add your user to the render and video groups, then log in again")
	case blocked > 0:
		d.add("permissions", checkFail, fmt.Sprintf("you cannot open %d of the card's %d device nodes", blocked, found),
			"look at ls -l /dev/nvidia*: your user needs read and write access")
	default:
		d.add("permissions", checkOK, fmt.Sprintf("you can open all %d device nodes", found), "")
	}
}

func (d *diagnosis) systemd() {
	switch {
	case d.sys.goos != "linux":
		d.add("systemd", checkSkip, "Linux only", "")
	case d.sys.scope():
		d.add("systemd", checkOK, "the user manager takes scopes, so an engine outlives a restart of the gateway", "")
	default:
		next := "run berth from a login session of your user, or run loginctl enable-linger to keep the user manager up"
		if os.Getenv("XDG_RUNTIME_DIR") == "" {
			next = "XDG_RUNTIME_DIR is not set in this shell: log in as your user (not through su or sudo) and run berth doctor again"
		}
		d.add("systemd", checkWarn, "no systemd user manager answers, so engines start without a scope and end with whatever started them", next)
	}
}

func (d *diagnosis) cgroups() {
	switch {
	case d.sys.goos != "linux":
		d.add("cgroups", checkSkip, "Linux only", "")
	case d.sys.cgroup2():
		d.add("cgroups", checkOK, "cgroup v2", "")
	default:
		d.add("cgroups", checkWarn, "no cgroup v2, so Berth cannot tell which scope a process or its RAM belongs to",
			"boot with the unified cgroup hierarchy (systemd.unified_cgroup_hierarchy=1)")
	}
}

func (d *diagnosis) listeners(ctx context.Context) {
	if d.cfgErr != nil {
		for _, name := range []string{"gateway", "harbor"} {
			d.add(name, checkUnknown, "berth.toml does not load, so its listen address is unknown", "fix the config check first")
		}
		return
	}
	d.listener(ctx, "gateway", resolveListen("", d.cfg.Gateway.Listen, DefaultGatewayListen), "/v1/models", func(r *http.Response) bool {
		// No key is sent: the refusal names the realm, which is the answer.
		return strings.Contains(r.Header.Get("WWW-Authenticate"), `realm="berth"`)
	})
	d.listener(ctx, "harbor", resolveListen("", d.cfg.Harbor.Listen, DefaultHarborListen), "/v1/mode", func(r *http.Response) bool {
		var m struct{ Mode string }
		err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&m)
		return err == nil && (m.Mode == "loopback" || m.Mode == "lan")
	})
}

// listener is one of Berth's own ports: Berth answers there, something else
// does, or nothing does. Both servers are optional, so silence is a fault
// only when the service is installed.
func (d *diagnosis) listener(ctx context.Context, name, addr, path string, ours func(*http.Response) bool) {
	shown := redact.Addr(addr)
	host, _, _ := net.SplitHostPort(addr)
	if !onThisMachine(host) {
		d.add(name, checkFail, shown+" is not an address of this machine", "correct ["+name+"] listen in berth.toml")
		return
	}
	// A listener on every address is called on loopback: Windows does not
	// connect to 0.0.0.0.
	call := addr
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		_, port, _ := net.SplitHostPort(addr)
		call = net.JoinHostPort("localhost", port)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+call+path, nil)
	if err != nil {
		d.add(name, checkFail, shown+" is not an address berth can call", "correct ["+name+"] listen in berth.toml")
		return
	}
	resp, err := localClient().Do(req)
	unit := d.units["berth-"+name]
	switch {
	case err == nil:
		defer resp.Body.Close()
		if ours(resp) {
			d.add(name, checkOK, "answers on "+shown, "")
			return
		}
		d.add(name, checkFail, "another program answers on "+shown, "stop that program, or set ["+name+"] listen in berth.toml to a free port")
	case !errors.Is(err, syscall.ECONNREFUSED) && !refused(err):
		d.add(name, checkFail, shown+" did not give an HTTP answer: "+d.names.Text(err.Error()),
			"see which program holds the port, or set ["+name+"] listen in berth.toml to a free one")
	case unit.Installed:
		d.add(name, checkFail, "the service is installed and nothing listens on "+shown, "run berth service status, then read the berth-"+name+" log")
	default:
		d.add(name, checkSkip, "not running on "+shown+"; it is optional", "")
	}
}

// refused is the Windows spelling of a refused connection (WSAECONNREFUSED),
// which is not syscall.ECONNREFUSED there.
func refused(err error) bool {
	const wsaeconnrefused = syscall.Errno(10061)
	return runtime.GOOS == "windows" && errors.Is(err, wsaeconnrefused)
}

func (d *diagnosis) engines(ctx context.Context) {
	if d.cfgErr != nil {
		d.add("engines", checkUnknown, "berth.toml does not load, so its engines are unknown", "fix the config check first")
		return
	}
	if len(d.cfg.Engine) == 0 {
		d.add("engines", checkSkip, "no [[engine]] in berth.toml; berthd finds engines on their usual ports", "")
		return
	}
	found := make([]doctorCheck, len(d.cfg.Engine))
	var wg sync.WaitGroup
	for i, e := range d.cfg.Engine {
		wg.Go(func() { found[i] = d.engine(ctx, i, e) })
	}
	wg.Wait()
	d.doc.Checks = append(d.doc.Checks, found...)
}

// engine reads one engine with its own reader. The read carries no
// credential: a refusal proves the engine is there, and berth doctor never
// has to open a key.
func (d *diagnosis) engine(ctx context.Context, i int, e config.Engine) doctorCheck {
	k := doctorCheck{Name: fmt.Sprintf("engine[%d]", i)}
	at := e.Type + " on " + redact.URL(e.URL)
	u, err := url.Parse(e.URL)
	if err != nil || !onThisMachine(u.Hostname()) {
		k.Status, k.Detail = checkSkip, e.Type+" on another machine: berth doctor calls nothing off this one"
		k.Next = "run berth engine check to read it"
		return k
	}
	u.User = nil
	e.URL, e.APIKeyEnv, e.APIKeyFile = u.String(), "", ""
	w := &engines.Watcher{Engines: []config.Engine{e}, Client: localClient()}
	w.PollOnce(ctx)
	got := w.Snapshot()[0]
	switch {
	case got.Up && got.Error != "":
		k.Status, k.Detail = checkOK, at+" answers and asks for a key, which berth doctor does not send"
	case got.Up:
		k.Status, k.Detail = checkOK, at+" answers"
	case e.Front != "" && strings.Contains(got.Error, ": 503"):
		k.Status, k.Detail = checkOK, at+" is parked in RAM"
	case len(e.Start) > 0 && nothingListens(got.Error):
		k.Status, k.Detail = checkSkip, at+" is not running; the gateway starts it for a request"
	default:
		k.Status, k.Detail = checkFail, at+" does not answer: "+d.names.Text(got.Error)
		k.Next = "start the engine, or correct its url and type in berth.toml; berth engine check reads it again"
	}
	return k
}

// nothingListens reads the reader's error, which carries only the text.
func nothingListens(why string) bool {
	return strings.Contains(why, "connection refused") || strings.Contains(why, "actively refused")
}

// errOffMachine ends a call that would have left this machine.
var errOffMachine = errors.New("not on this machine")

// localClient calls this machine only. It checks the address at the dial, so
// a redirect, a proxy variable or an address an engine reports cannot send a
// request anywhere else.
func localClient() *http.Client {
	return &http.Client{Timeout: doctorTimeout, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if !onThisMachine(host) {
				return nil, errOffMachine
			}
			var dialer net.Dialer
			if host != "localhost" {
				return dialer.DialContext(ctx, network, addr)
			}
			// Both loopbacks by number: the name is never looked up.
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
			if err != nil {
				if six, err6 := dialer.DialContext(ctx, network, net.JoinHostPort("::1", port)); err6 == nil {
					return six, nil
				}
			}
			return conn, err
		},
	}}
}

// onThisMachine is whether host is an address of this machine, decided
// without a name lookup: any name but localhost counts as elsewhere.
func onThisMachine(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

func runDoctor(c *Context) int {
	fs := c.FlagSet()
	sock := fs.String("socket", defaultSocket(), "berthd socket ($BERTH_SOCKET)")
	cfgPath := fs.String("config", config.DefaultPath(), "berth.toml ($BERTH_CONFIG; missing = built-in defaults)")
	if code, done := c.Parse(fs); done {
		return code
	}
	if code, done := c.noArgs(); done {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d := diagnose(ctx, c, *cfgPath, *sock)
	return c.Write(doctorView{doc: d.doc}, d.doc.failure())
}

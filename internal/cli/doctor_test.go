// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/server"
)

// soundMachine is a machine on which every check passes, and which no test
// can take past itself to nvidia-smi, systemctl or schtasks.
func soundMachine() doctorSystem {
	card := gpu.Device{Index: 0, Name: "NVIDIA GeForce RTX 4090", Total: 24 << 30, Free: 20 << 30}
	return doctorSystem{
		goos:  "linux",
		cards: func(context.Context) ([]gpu.Device, error) { return []gpu.Device{card}, nil },
		read: func(context.Context, int) (gpu.Snapshot, error) {
			return gpu.Snapshot{Devices: []gpu.Device{card}, Total: card.Total, Free: card.Free}, nil
		},
		inVM:    func() bool { return false },
		nodes:   func(bool) (int, int) { return 3, 0 },
		scope:   func() bool { return true },
		cgroup2: func() bool { return true },
		service: serviceOps{
			run: func(context.Context, string, ...string) (string, error) {
				if runtime.GOOS == "windows" {
					return "ERROR: The system cannot find the file specified.", errors.New("exit status 1")
				}
				return "inactive", nil
			},
			unitDir: func() (string, error) { return filepath.Join(os.TempDir(), "berth-no-units"), nil },
		},
	}
}

func useMachine(t *testing.T, m doctorSystem) {
	t.Helper()
	was := doctorMachine
	doctorMachine = func() doctorSystem { return m }
	t.Cleanup(func() { doctorMachine = was })
}

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return strings.TrimPrefix(s.URL, "http://")
}

// closedPort is a loopback address nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// quietPorts keeps the gateway and harbor checks off the real default ports.
func quietPorts(t *testing.T) string {
	return "[gateway]\nlisten = \"" + closedPort(t) + "\"\n[harbor]\nlisten = \"" + closedPort(t) + "\"\n"
}

func listsModels(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
}

// doctorJSON runs berth doctor and returns its checks by name.
func doctorJSON(t *testing.T, args ...string) (int, doctorDoc, map[string]doctorCheck) {
	t.Helper()
	code, out, _ := runCLI(t, append([]string{"doctor", "--format", "json"}, args...)...)
	var doc doctorDoc
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("json %q: %v", out, err)
	}
	by := map[string]doctorCheck{}
	for _, k := range doc.Checks {
		by[k.Name] = k
		if (k.Status == checkFail || k.Status == checkUnknown || k.Status == checkWarn) && k.Next == "" {
			t.Errorf("%s is %s and names no next step", k.Name, k.Status)
		}
	}
	return code, doc, by
}

func TestDoctorSoundSetup(t *testing.T) {
	isolate(t)
	useMachine(t, soundMachine())
	gateway := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("doctor sent a key to the gateway")
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="berth"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	harbor := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"mode":"loopback"}`)) })
	engine := serve(t, listsModels)
	cfg := writeConfig(t, "[gateway]\nlisten = \""+gateway+"\"\n[harbor]\nlisten = \""+harbor+"\"\n"+
		"[[engine]]\nname = \"a\"\ntype = \"openai\"\nurl = \"http://"+engine+"\"\n")
	sock := startDaemon(t)

	code, doc, by := doctorJSON(t, "--config", cfg, "--socket", sock)
	if code != ExitOK || doc.Status != "ok" {
		t.Fatalf("exit %d, %+v", code, doc)
	}
	for _, name := range []string{"config", "daemon", "leases", "driver", "permissions", "systemd", "cgroups", "gateway", "harbor", "engine[0]"} {
		if by[name].Status != checkOK {
			t.Errorf("%s = %+v, want ok", name, by[name])
		}
	}

	code, out, errOut := runCLI(t, "doctor", "--config", cfg, "--socket", sock)
	if code != ExitOK || errOut != "" || strings.Count(out, "\n") != 11 {
		t.Errorf("human: exit %d, stderr %q, stdout %q: want a head and one line per check", code, errOut, out)
	}
	_, out, _ = runCLI(t, "doctor", "--config", cfg, "--socket", sock, "--format", "yaml")
	var y doctorDoc
	if err := yaml.Unmarshal([]byte(out), &y); err != nil || len(y.Checks) != 10 {
		t.Errorf("yaml: %v, %+v", err, y)
	}
}

// A stopped daemon and a missing driver are two faults, and every other
// check still gives its answer.
func TestDoctorNoDaemonNoDriver(t *testing.T) {
	home := isolate(t)
	m := soundMachine()
	m.cards = func(context.Context) ([]gpu.Device, error) { return nil, errors.New("no supported GPU backend") }
	m.nodes = func(bool) (int, int) { return 0, 0 }
	useMachine(t, m)
	engine := serve(t, listsModels)
	cfg := writeConfig(t, quietPorts(t)+"[[engine]]\nname = \"a\"\ntype = \"openai\"\nurl = \"http://"+engine+"\"\n")
	code, doc, by := doctorJSON(t, "--config", cfg)
	if code != ExitFail || doc.Status != "failed" {
		t.Fatalf("exit %d, %+v", code, doc)
	}
	for name, want := range map[string]string{"config": checkOK, "daemon": checkFail, "leases": checkUnknown, "driver": checkFail,
		"permissions": checkUnknown, "systemd": checkOK, "gateway": checkSkip, "harbor": checkSkip, "engine[0]": checkOK} {
		if by[name].Status != want {
			t.Errorf("%s = %+v, want %s", name, by[name], want)
		}
	}
	if !strings.Contains(by["driver"].Detail, "no supported GPU backend") {
		t.Errorf("driver = %+v", by["driver"])
	}
	// Read only: no directory, key or state file appeared.
	if left, _ := os.ReadDir(home); len(left) != 0 {
		t.Errorf("berth doctor wrote %v", left)
	}
}

func TestDoctorBadConfig(t *testing.T) {
	isolate(t)
	useMachine(t, soundMachine())
	sock := startDaemon(t)
	for name, tc := range map[string]struct{ body, want string }{
		"syntax":  {"[[engine]]\nname = \"a\"\nurl = sk-planted-1\n", "line 3"},
		"unknown": {"planted_key = 1\n", "unknown keys"},
		"invalid": {"[[engine]]\nname = \"planted\"\ntype = \"openai\"\nurl = \"ftp://planted:planted@h\"\n", "engine[0]"},
		"type":    {"[engines]\nevery = \"planted\"\n", "line 2"},
	} {
		t.Run(name, func(t *testing.T) {
			code, _, by := doctorJSON(t, "--config", writeConfig(t, tc.body), "--socket", sock)
			got := by["config"]
			if code != ExitFail || got.Status != checkFail || !strings.Contains(got.Detail, tc.want) {
				t.Errorf("exit %d, config = %+v, want %q", code, got, tc.want)
			}
			if strings.Contains(got.Detail, "planted") {
				t.Errorf("config repeats a value: %q", got.Detail)
			}
			if by["daemon"].Status != checkOK || by["driver"].Status != checkOK || by["engines"].Status != checkUnknown {
				t.Errorf("the other checks stopped: %+v", by)
			}
		})
	}
	code, _, by := doctorJSON(t, "--config", filepath.Join(t.TempDir(), "none.toml"), "--socket", sock)
	if code != ExitFail || by["config"].Status != checkFail {
		t.Errorf("a missing --config: exit %d, %+v", code, by["config"])
	}
}

func TestDoctorEngines(t *testing.T) {
	isolate(t)
	useMachine(t, soundMachine())
	var left atomic.Bool
	redirect := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://192.0.2.1:9/planted", http.StatusFound)
	})
	keyed := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			left.Store(true)
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	t.Setenv("DOCTOR_TEST_KEY", "planted")
	down := closedPort(t)
	cfg := writeConfig(t, quietPorts(t)+`
[[engine]]
name = "down"
type = "vllm"
url = "http://`+down+`"
[[engine]]
name = "startable"
type = "vllm"
url = "http://`+closedPort(t)+`"
start = ["x"]
serves = ["m"]
[[engine]]
name = "away"
type = "vllm"
url = "http://192.0.2.1:8000"
[[engine]]
name = "redirects"
type = "vllm"
url = "http://`+redirect+`"
[[engine]]
name = "keyed"
type = "vllm"
url = "http://planted:planted@`+keyed+`"
api_key_env = "DOCTOR_TEST_KEY"
`)
	code, out, _ := runCLI(t, "doctor", "--config", cfg, "--socket", startDaemon(t))
	if code != ExitFail || strings.Contains(out, "planted") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	_, _, by := doctorJSON(t, "--config", cfg)
	for name, want := range map[string]string{"engine[0]": checkFail, "engine[1]": checkSkip, "engine[2]": checkSkip, "engine[3]": checkFail, "engine[4]": checkOK} {
		if by[name].Status != want {
			t.Errorf("%s = %+v, want %s", name, by[name], want)
		}
	}
	if !strings.Contains(by["engine[0]"].Detail, "vllm on http://"+down) {
		t.Errorf("engine[0] = %+v", by["engine[0]"])
	}
	if !strings.Contains(by["engine[3]"].Detail, "not on this machine") {
		t.Errorf("a redirect left this machine: %+v", by["engine[3]"])
	}
	if left.Load() {
		t.Error("doctor sent a credential")
	}
}

func TestDoctorListeners(t *testing.T) {
	isolate(t)
	m := soundMachine()
	useMachine(t, m)
	other := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) })
	away := writeConfig(t, "[gateway]\nlisten = \""+other+"\"\n[harbor]\nlisten = \"192.0.2.1:9798\"\n")
	_, _, by := doctorJSON(t, "--config", away)
	if k := by["gateway"]; k.Status != checkFail || !strings.Contains(k.Detail, "another program") {
		t.Errorf("gateway = %+v", k)
	}
	if k := by["harbor"]; k.Status != checkFail || !strings.Contains(k.Detail, "not an address of this machine") {
		t.Errorf("harbor = %+v", k)
	}
	if runtime.GOOS != "linux" {
		return
	}
	// An installed service with a silent port is a fault, not an option.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "berth-gateway.service"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.service.unitDir = func() (string, error) { return dir, nil }
	useMachine(t, m)
	_, _, by = doctorJSON(t, "--config", writeConfig(t, quietPorts(t)))
	if by["gateway"].Status != checkFail || by["harbor"].Status != checkSkip {
		t.Errorf("gateway = %+v, harbor = %+v", by["gateway"], by["harbor"])
	}
}

// A card in a VM, or on its way, must not be opened.
func TestDoctorLeavesACardInAVMAlone(t *testing.T) {
	isolate(t)
	m := soundMachine()
	m.inVM = func() bool { return true }
	m.cards = func(context.Context) ([]gpu.Device, error) { t.Error("the driver was asked"); return nil, nil }
	useMachine(t, m)
	_, _, by := doctorJSON(t, "--config", writeConfig(t, quietPorts(t)))
	if by["driver"].Status != checkSkip || by["permissions"].Status != checkSkip {
		t.Errorf("driver = %+v, permissions = %+v", by["driver"], by["permissions"])
	}
}

func TestDoctorPermissionsAndSystemd(t *testing.T) {
	isolate(t)
	m := soundMachine()
	m.nodes = func(bool) (int, int) { return 3, 2 }
	m.scope = func() bool { return false }
	m.cgroup2 = func() bool { return false }
	useMachine(t, m)
	_, _, by := doctorJSON(t, "--config", writeConfig(t, quietPorts(t)))
	if by["permissions"].Status != checkFail || by["systemd"].Status != checkWarn || by["cgroups"].Status != checkWarn {
		t.Errorf("%+v", by)
	}
	m.goos = "windows"
	useMachine(t, m)
	_, _, by = doctorJSON(t, "--config", writeConfig(t, quietPorts(t)))
	for _, name := range []string{"permissions", "systemd", "cgroups"} {
		if by[name].Status != checkSkip {
			t.Errorf("on windows %s = %+v", name, by[name])
		}
	}
}

func TestDoctorReadsWhatBerthdReports(t *testing.T) {
	isolate(t)
	useMachine(t, soundMachine())
	cfg := writeConfig(t, quietPorts(t))
	for name, tc := range map[string]struct {
		st           proto.Status
		check, state string
	}{
		"stuck":    {proto.Status{API: proto.APIVersion, Version: "test", Leases: []proto.Lease{{State: "stuck"}}}, "leases", checkFail},
		"probe":    {proto.Status{API: proto.APIVersion, Version: "test", GPUs: []proto.GPU{{ProbeErr: "exit status 9"}}}, "leases", checkFail},
		"stowaway": {proto.Status{API: proto.APIVersion, Version: "test", Squatters: []proto.Squatter{{PID: 7}}}, "leases", checkWarn},
		"old":      {proto.Status{API: proto.APIVersion, Version: "0.6.0"}, "daemon", checkWarn},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, by := doctorJSON(t, "--config", cfg, "--socket", fakeBerthd(t, tc.st, nil))
			if by[tc.check].Status != tc.state {
				t.Errorf("%s = %+v, want %s", tc.check, by[tc.check], tc.state)
			}
		})
	}
}

func TestDoctorExitCodes(t *testing.T) {
	for _, tc := range []struct {
		states []string
		want   int
	}{
		{[]string{checkOK, checkWarn, checkSkip}, ExitOK},
		{[]string{checkOK, checkUnknown}, ExitSystem},
		{[]string{checkUnknown, checkFail}, ExitFail},
	} {
		var doc doctorDoc
		for _, s := range tc.states {
			doc.Checks = append(doc.Checks, doctorCheck{Status: s})
		}
		got := ExitOK
		if e := doc.failure(); e != nil {
			got = e.Code
		}
		if got != tc.want {
			t.Errorf("%v: exit %d, want %d", tc.states, got, tc.want)
		}
	}
}

func TestLocalClientStaysHere(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:3128")
	for _, u := range []string{"http://192.0.2.1:80", "http://example.com"} {
		if _, err := localClient().Get(u); !errors.Is(err, errOffMachine) {
			t.Errorf("GET %s = %v, want errOffMachine", u, err)
		}
	}
}

// fakeBerthd answers a status and an event request with what it is given,
// so a test can put any text on the wire.
func fakeBerthd(t *testing.T, st proto.Status, events []proto.Event) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "b.sock")
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			conn := proto.NewConn(raw)
			if m, err := conn.Recv(); err == nil {
				switch m.Op {
				case proto.OpStatus:
					_ = conn.Send(proto.Msg{Op: proto.OpStatus, Status: &st})
				case proto.OpEvents:
					for i := range events {
						_ = conn.Send(proto.Msg{Op: proto.OpEvent, Event: &events[i]})
					}
				default:
					t.Errorf("a read-only command sent %q", m.Op)
				}
			}
			raw.Close()
		}
	}()
	return sock
}

// The report's own test plants one secret in every place a person can put
// one, then looks for it in every byte that reaches disk or the terminal.
func TestReportHoldsNoSecret(t *testing.T) {
	home := isolate(t)
	useMachine(t, soundMachine())
	const secret = "sk-planted-7f3a"
	key := filepath.Join(home, "planted.key")
	if err := os.WriteFile(key, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLANTED_ENV", secret)
	cfg := writeConfig(t, quietPorts(t)+`
[squatters]
allow = ["planted-app"]
[models]
dirs = ["/planted/models"]
[[engine]]
name = "planted-engine"
type = "custom"
url = "http://planted:`+secret+`@`+closedPort(t)+`?key=`+secret+`"
health = "/health?token=`+secret+`"
api_key_env = "PLANTED_ENV"
start = ["planted-server", "--api-key", "`+secret+`"]
serves = ["planted-model"]
drain_post = "http://127.0.0.1:1/unload?key=`+secret+`"
park = "hook"
park_url = "http://planted:`+secret+`@127.0.0.1:1/park"
resume_url = "http://planted:`+secret+`@127.0.0.1:1/resume"
container = "planted-box"
[[engine]]
name = "planted-two"
type = "openai"
url = "http://planted.example.net:8000"
api_key_file = "`+tomlPath(key)+`"
[[claim]]
name = "planted-claim"
exe = ["planted"]
cmdline = "`+secret+`"
[[peer]]
name = "planted-peer"
url = "https://planted.example.ts.net"
key_file = "`+tomlPath(key)+`"
`)
	st := proto.Status{API: proto.APIVersion, Version: "test " + secret, ProbeErr: "nvidia-smi --key " + secret,
		GPUs:      []proto.GPU{{Card: "gpu0", Name: "planted card", ProbeErr: secret}},
		Leases:    []proto.Lease{{ID: "planted-engine-3", Engine: "planted-engine", Group: "planted-group", Priority: secret, State: "active", Containers: []string{secret}}},
		Waiting:   []proto.Lease{{ID: secret, Engine: secret}},
		Squatters: []proto.Squatter{{PID: 9, Name: "/home/planted/" + secret, Container: secret, Run: secret}},
		Engines:   []proto.Engine{{Name: "planted-engine", URL: "http://planted:" + secret + "@h/", Error: "GET http://h?key=" + secret, Models: []proto.Model{{Name: secret, File: secret}}}},
		Claims:    []proto.Claim{{Name: "planted-claim", Procs: secret, Lease: secret}}}
	events := []proto.Event{
		{Seq: 1, Kind: proto.EvGranted, Lease: "planted-engine-3", Engine: "planted-engine", Detail: "resumed in 3.2 s"},
		{Seq: 2, Kind: proto.EvRefused, Engine: secret, Detail: `held by planted-engine, "` + secret + `" Authorization: Bearer ` + secret},
	}
	check := func(t *testing.T, args ...string) map[string]string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "report")
		code, out, errOut := runCLI(t, append([]string{"report", "--out", dir}, args...)...)
		if code != ExitOK || !strings.Contains(out, dir) {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
		}
		got := map[string]string{"stdout": strings.ReplaceAll(out, dir, ""), "stderr": errOut}
		found, err := os.ReadDir(dir)
		if err != nil || len(found) != 4 {
			t.Fatalf("files %v, %v", found, err)
		}
		for _, f := range found {
			b, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				t.Fatal(err)
			}
			got[f.Name()] = string(b)
			if fi, _ := f.Info(); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
				t.Errorf("%s has mode %v", f.Name(), fi.Mode())
			}
		}
		for name, text := range got {
			for _, bad := range []string{"planted", "7f3a", "PLANTED_ENV", home} {
				if strings.Contains(text, bad) {
					t.Errorf("%s holds %q:\n%s", name, bad, text)
				}
			}
		}
		return got
	}

	got := check(t, "--config", cfg, "--socket", fakeBerthd(t, st, events))
	for name, want := range map[string]string{
		"doctor.txt":   "engine[0]",
		"status.json":  `"id": "engine[0]-3"`,
		"events.jsonl": `"detail":"resumed in 3.2 s"`,
		"berth.toml":   `type = "custom"`,
	} {
		if !strings.Contains(got[name], want) {
			t.Errorf("%s lacks %s:\n%s", name, want, got[name])
		}
	}

	// With berthd down, the same events come from its file, which stays as
	// it was.
	file := filepath.Join(t.TempDir(), "events.jsonl")
	var body []byte
	for _, e := range events {
		b, _ := json.Marshal(e)
		body = append(append(body, b...), '\n')
	}
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	got = check(t, "--config", cfg, "--events", file)
	if strings.Count(got["events.jsonl"], "\n") != 2 || !strings.Contains(got["status.json"], "daemon not running") {
		t.Errorf("events %q, status %q", got["events.jsonl"], got["status.json"])
	}
	if b, _ := os.ReadFile(file); string(b) != string(body) {
		t.Error("the event file changed")
	}

	// A config that does not load is where a key is most likely misplaced.
	check(t, "--config", writeConfig(t, "[[engine]]\nname = \"planted\"\napi_key = \""+secret+"\"\n"))
	check(t, "--config", writeConfig(t, "[[engine]]\nname = \"planted\"\nurl = "+secret+"\n"))
}

func TestReportKeepsWhatIsThere(t *testing.T) {
	isolate(t)
	useMachine(t, soundMachine())
	dir := t.TempDir()
	code, out, errOut := runCLI(t, "report", "--out", dir, "--config", writeConfig(t, quietPorts(t)))
	if code != ExitSystem || out != "" || !strings.Contains(errOut, "--out") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("wrote %v into a directory that was there", left)
	}
}

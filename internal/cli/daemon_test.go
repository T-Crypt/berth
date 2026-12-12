// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/node"
)

// The daemon flag wins when it was typed; the file sets the window otherwise.
func TestReattachWindowFlagWins(t *testing.T) {
	cfg := config.Config{}
	cfg.Daemon.ReattachWindow.Duration = 30 * time.Second
	c := &Context{setFlags: map[string]bool{}}
	if got := reattachWindow(c, 45*time.Second, cfg); got != 30*time.Second {
		t.Errorf("config window = %s, want 30s", got)
	}
	c.setFlags["reattach-window"] = true
	if got := reattachWindow(c, 45*time.Second, cfg); got != 45*time.Second {
		t.Errorf("flag window = %s, want 45s", got)
	}
}

// broker.comfySquat fires only for engines this list names; a dropped entry
// silently turns every squat into a contested grant.
func TestComfyEngines(t *testing.T) {
	cfg := config.Config{Engine: []config.Engine{
		{Name: "llama-swap", Type: "llama-swap", URL: "http://127.0.0.1:9090"},
		{Name: "comfyui", Type: "comfyui", URL: "http://127.0.0.1:8188"},
		{Name: "ollama", Type: "ollama", URL: "http://127.0.0.1:11434"},
	}}
	got := comfyEngines(cfg)
	want := []broker.ComfyEngine{{Name: "comfyui", URL: "http://127.0.0.1:8188"}}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("comfyEngines = %+v, want %+v", got, want)
	}
	if g := comfyEngines(config.Config{}); len(g) != 0 {
		t.Errorf("empty config = %+v, want none", g)
	}
}

// The arming line is emitted for the empty case too: a silently empty list is
// the #19 regression (every squat becomes a contested grant), and only this
// line can say so in the daemon log.
func TestLogComfyArmed(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	logComfyArmed(log, nil)
	if !strings.Contains(buf.String(), "not armed") {
		t.Fatalf("empty list log = %q, want a not-armed line", buf.String())
	}

	buf.Reset()
	logComfyArmed(log, []broker.ComfyEngine{{Name: "comfyui", URL: "http://127.0.0.1:8188"}})
	out := buf.String()
	if !strings.Contains(out, "armed") || !strings.Contains(out, "comfyui") || !strings.Contains(out, "http://127.0.0.1:8188") {
		t.Fatalf("armed log = %q, want the engine name and url", out)
	}
}

func TestGPUSelectionValidationPrecedesHardwareAndServiceAccess(t *testing.T) {
	for _, args := range [][]string{
		{"daemon", "--gpu-backend", "unknown"},
		{"daemon", "--gpu", "-1"},
		{"service", "install", "--gpu-backend", "unknown", "--dry-run"},
		{"service", "install", "--gpu", "-1", "--dry-run"},
		{"daemon", "--gpu", "02:00.0"},
		{"service", "install", "--gpu", "0000:02:00.0", "--gpu-backend", "amd", "--dry-run"},
	} {
		code, _, errOut := runCLI(t, args...)
		if code != ExitFail {
			t.Fatalf("%v: exit %d, stderr %s", args, code, errOut)
		}
	}
}

// berth service install writes the --gpu the daemon reads: all, or the
// list with each address in sysfs form.
func TestServiceInstallTakesEveryCardSelection(t *testing.T) {
	for in, want := range map[string]string{
		"all":                "--gpu all",
		"1,00000000:02:00.0": "--gpu 1,0000:02:00.0",
	} {
		code, out, errOut := runCLI(t, "service", "install", "--gpu", in, "--dry-run")
		if code != ExitOK || !strings.Contains(out, want) {
			t.Errorf("--gpu %s: exit %d, stdout %q, stderr %q, want %q", in, code, out, errOut, want)
		}
	}
	if code, out, _ := runCLI(t, "service", "install", "--dry-run"); code != ExitOK || !strings.Contains(out, "--gpu all") {
		t.Errorf("no --gpu: exit %d, stdout %q, want the unit to govern every card", code, out)
	}
	if code, _, _ := runCLI(t, "service", "install", "--gpu", "1,0000:02:00.0", "--gpu-backend", "amd", "--dry-run"); code != ExitFail {
		t.Errorf("an AMD list with a PCI address: exit %d, want %d", code, ExitFail)
	}
}

// A card picked by index (--gpu all, --gpu 3) still answers to its PCI
// address in either form, as one picked by address does (#189).
func TestCardPickedByIndexAnswersToItsAddress(t *testing.T) {
	snap := gpu.Snapshot{Index: 3, Devices: []gpu.Device{
		{Index: 0, BusID: "00000000:01:00.0"},
		{Index: 3, BusID: "00000000:09:00.0"},
	}}
	n, err := node.New(nil, nil,
		&node.Card{Name: "gpu0", Addr: cardAddr(gpuSel{index: 0}, gpu.Snapshot{Index: 0, Devices: snap.Devices})},
		&node.Card{Name: "gpu3", Addr: cardAddr(gpuSel{index: 3}, snap)})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"0000:09:00.0", "00000000:09:00.0", "gpu3"} {
		c, err := n.Card(key)
		if err != nil {
			t.Errorf("%s: %v", key, err)
			continue
		}
		if c.Name != "gpu3" {
			t.Errorf("%s names %s, want gpu3", key, c.Name)
		}
	}
	if got := cardAddr(gpuSel{index: 3, addr: "0000:09:00.0"}, gpu.Snapshot{}); got != "0000:09:00.0" {
		t.Errorf("picked by address: %q, want 0000:09:00.0", got)
	}
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/contract"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/server"
)

// Without berthd, berth contract still prints what berth.toml declares and
// marks every measured number unknown; a name nobody knows is refused with
// the names that exist.
func TestContractWithoutBerthd(t *testing.T) {
	home := isolate(t)
	cfg := filepath.Join(home, "berth.toml")
	if err := os.WriteFile(cfg, []byte("[[engine]]\nname = \"qwen\"\ntype = \"llamacpp\"\nurl = \"http://127.0.0.1:8080\"\npriority = \"foreground\"\nneeds_mib = 14000\nmin_turn = \"5m\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCLI(t, "contract", "qwen", "--config", cfg, "--format", "json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var got struct {
		InConfig bool `json:"in_config"`
		VRAM     struct {
			Bytes  uint64 `json:"bytes"`
			Source string `json:"source"`
		} `json:"vram"`
		LastPeak struct {
			Source string `json:"source"`
			Why    string `json:"why"`
		} `json:"last_peak"`
		MinTurn struct {
			Seconds float64 `json:"seconds"`
			Source  string  `json:"source"`
		} `json:"min_turn"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !got.InConfig || got.VRAM.Bytes != 14000<<20 || got.VRAM.Source != "declared" ||
		got.LastPeak.Source != "unknown" || got.LastPeak.Why != "berthd did not answer" ||
		got.MinTurn.Seconds != 300 || got.MinTurn.Source != "declared" {
		t.Fatalf("contract = %+v", got)
	}

	code, out, _ = runCLI(t, "contract", "qwen", "--config", cfg)
	if code != 0 || !strings.Contains(out, "berthd unreachable") || !strings.Contains(out, "14000 MiB") {
		t.Fatalf("human (exit %d):\n%s", code, out)
	}

	code, _, errOut = runCLI(t, "contract", "nope", "--config", cfg)
	if code == 0 || !strings.Contains(errOut, `no engine named "nope"`) || !strings.Contains(errOut, "known: qwen") {
		t.Fatalf("unknown name (exit %d): %s", code, errOut)
	}
}

// An unknown learned size has no byte count, just like a whole-card
// lease. The human view must distinguish the two.
func TestContractUnknownSize(t *testing.T) {
	cfg := filepath.Join(isolate(t), "berth.toml")
	if err := os.WriteFile(cfg, []byte("[[engine]]\nname = \"qwen\"\ntype = \"llamacpp\"\nurl = \"http://127.0.0.1:8080\"\nlearn_size = true\ngpu = \"gpu1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCLI(t, "contract", "qwen", "--config", cfg)
	if code != 0 || !strings.Contains(strings.Join(strings.Fields(out), " "), "vram - unknown") {
		t.Fatalf("contract (exit %d): %s\n%s", code, errOut, out)
	}
}

// Each broker learns a separate footprint. A run on gpu0 says nothing
// about gpu1, even when the two engines have the same name.
func TestContractUsesTheSelectedCardsRuns(t *testing.T) {
	dir := isolate(t)
	sock, cfg := filepath.Join(dir, "s"), filepath.Join(dir, "berth.toml")
	if err := os.WriteFile(cfg, []byte(`[[engine]]
name = "main"
type = "llamacpp"
url = "http://127.0.0.1:8080"
gpu = "gpu1"
learn_size = true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	events, ids, seq, ledger := node.Shared()
	var cards []*node.Card
	probes := []*procCard{{}, {index: 1}}
	for i, name := range []string{"gpu0", "gpu1"} {
		b := broker.New(broker.Config{Card: name, Events: events, IDs: ids, Seq: seq, Ledger: ledger,
			Reserve: 1 << 30, Log: log}, probes[i], procs.Map{101: 100})
		b.Tick(ctx)
		cards = append(cards, &node.Card{Name: name, B: b})
	}
	n, err := node.New(events, ids, cards...)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(ctx, ln, n, server.Extras{}, log)

	run := func(i int, mib uint64) {
		t.Helper()
		b := cards[i].B
		l, err := b.Acquire(ctx, broker.Request{Engine: "main", Priority: broker.Foreground}, nil)
		if err != nil {
			t.Fatal(err)
		}
		l.Attach(100)
		probes[i].set(gpu.Proc{PID: 101, Used: mib << 20})
		b.Tick(ctx)
		l.Release()
		probes[i].set()
		b.Tick(ctx)
	}
	check := func(last, size uint64, source contract.Source) {
		t.Helper()
		code, out, why := runCLI(t, "contract", "main", "--socket", sock, "--config", cfg, "--format", "json")
		var got contract.Contract
		if code != 0 || json.Unmarshal([]byte(out), &got) != nil {
			t.Fatalf("exit %d: %s %s", code, why, out)
		}
		if got.LastPeak.Bytes != last<<20 || got.VRAM.Bytes != size<<20 || got.VRAM.Source != source {
			t.Errorf("last %d MiB, request %d MiB (%s), want %d and %d (%s)", got.LastPeak.Bytes>>20, got.VRAM.Bytes>>20, got.VRAM.Source, last, size, source)
		}
	}
	run(0, 4096)
	check(0, 0, contract.Default)
	run(1, 7680)
	check(7680, 8192, contract.Measured)
	run(1, 23040)
	check(23040, 0, contract.Measured) // plus 512 MiB fills the 23 GiB left after the reserve
	run(1, 2048)
	check(2048, 0, contract.Measured) // the last run changes, the high-water mark stays

	// A regular status still describes the machine and keeps the first
	// footprint of each name, even after the targeted reads above.
	st, why := contractStatus(sock)
	if st == nil || len(st.GPUs) != 2 || len(st.Footprints) != 1 || st.Footprints[0].Bytes != 4096<<20 {
		t.Fatalf("machine status: %+v %s", st, why)
	}
}

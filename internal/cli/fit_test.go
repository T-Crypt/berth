// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/server"
)

// berth fit for a model ranks every engine that serves it in berth.toml's
// order, against a real berthd; without berthd every card is out of reach;
// a name nothing serves is refused with the engines that exist.
func TestFitAgainstADaemon(t *testing.T) {
	home := isolate(t)
	sock := startDaemon(t)
	cfg := filepath.Join(home, "berth.toml")
	toml := "[[engine]]\nname = \"a\"\ntype = \"llamacpp\"\nurl = \"http://127.0.0.1:8080\"\nserves = [\"m\"]\ngpu = \"gpu1\"\n" +
		"[[engine]]\nname = \"b\"\ntype = \"llamacpp\"\nurl = \"http://127.0.0.1:8081\"\nserves = [\"m\"]\ngpu = \"gpu0\"\n"
	if err := os.WriteFile(cfg, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCLI(t, "fit", "m", "--config", cfg, "--socket", sock, "--format", "json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var doc struct {
		Pick struct {
			Engine, Path, Why string
		} `json:"pick"`
		Candidates []struct {
			Engine, Path string
			Start        struct{ Source string }
		} `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// a comes first in berth.toml, but its card is not one berthd reports:
	// b on the free card wins, and a waits.
	if doc.Pick.Engine != "b" || doc.Pick.Path != "free" || doc.Pick.Why != "the card is free" ||
		len(doc.Candidates) != 2 || doc.Candidates[1].Engine != "a" || doc.Candidates[1].Path != "blocked" ||
		doc.Candidates[0].Start.Source != "unknown" {
		t.Fatalf("fit = %s", out)
	}

	code, out, _ = runCLI(t, "fit", "m", "--config", cfg, "--socket", sock)
	if code != 0 || !strings.HasPrefix(out, "m: b, free, the card is free\n") || !strings.Contains(out, "ENGINE") {
		t.Fatalf("human (exit %d):\n%s", code, out)
	}

	code, out, _ = runCLI(t, "fit", "a", "--config", cfg, "--socket", filepath.Join(home, "none.sock"))
	if code != 0 || !strings.HasPrefix(out, "a: blocked, berthd did not report the card\n") || !strings.Contains(out, "berthd unreachable") {
		t.Fatalf("offline (exit %d):\n%s", code, out)
	}

	code, _, errOut = runCLI(t, "fit", "nope", "--config", cfg, "--socket", sock)
	if code == 0 || !strings.Contains(errOut, `no engine named "nope", and none serves it`) || !strings.Contains(errOut, "engines: a, b") {
		t.Fatalf("unknown (exit %d): %s", code, errOut)
	}
}

// A model no berth.toml engine names or serves is still found the way the
// gateway finds it: a live llama-swap lists it on /v1/models, so berth fit
// ranks the model itself on llama-swap's card.
func TestFitFindsAModelALiveEngineLists(t *testing.T) {
	home := isolate(t)
	ls := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"object":"list","data":[{"id":"Defiance-27B"},{"id":"Dirk-27B"}]}`)
	}))
	t.Cleanup(ls.Close)
	sock := startDaemonWith(t, server.Extras{Engines: func() []proto.Engine {
		return []proto.Engine{{Name: "llama-swap", Type: "llama-swap", URL: ls.URL, Up: true, State: "up"}}
	}})
	cfg := filepath.Join(home, "berth.toml")
	if err := os.WriteFile(cfg, []byte("[[engine]]\nname = \"llama-swap\"\ntype = \"llama-swap\"\nurl = \""+ls.URL+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCLI(t, "fit", "Dirk-27B", "--config", cfg, "--socket", sock)
	if code != 0 || !strings.HasPrefix(out, "Dirk-27B: free, the card is free\n") {
		t.Fatalf("exit %d:\n%s%s", code, out, errOut)
	}

	code, _, errOut = runCLI(t, "fit", "nope", "--config", cfg, "--socket", sock)
	if code == 0 || !strings.Contains(errOut, `no engine named "nope", and none serves it`) {
		t.Fatalf("unknown (exit %d): %s", code, errOut)
	}
}

// The same client name can mean a different native model per card.
// An exact engine name still asks where that one engine would fit.
func TestFitRanksEnginesServingAnAlias(t *testing.T) {
	home := isolate(t)
	sock := startDaemon(t)
	path := filepath.Join(home, "berth.toml")
	const cfg = `[[engine]]
name="first"
type="llamacpp"
url="http://127.0.0.1:8080"
gpu="gpu1"
serves=["large","mixed"]
aliases={assistant="large"}

[[engine]]
name="second"
type="llamacpp"
url="http://127.0.0.1:8081"
gpu="gpu0"
serves=["small"]
aliases={assistant="small",mixed="small",first="small"}
`
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"assistant", "mixed", "first"} {
		code, out, errOut := runCLI(t, "fit", name, "--config", path, "--socket", sock, "--format", "json", "--explain")
		var doc struct {
			Name       string
			Pick       struct{ Engine, Path string }
			Candidates []struct{ Engine, Path string }
		}
		if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || doc.Name != name {
			t.Errorf("fit %s (exit %d): %s%s", name, code, out, errOut)
			continue
		}
		if name == "first" {
			if len(doc.Candidates) != 1 || doc.Pick.Engine != "first" {
				t.Errorf("engine lookup: %s", out)
			}
		} else if doc.Pick.Engine != "second" || doc.Pick.Path != "free" || len(doc.Candidates) != 2 || doc.Candidates[1].Engine != "first" || doc.Candidates[1].Path != "blocked" {
			t.Errorf("wrong candidates for %s: %s", name, out)
		}
	}
}

// An engine can still list a model while it gives the card back. The
// gateway skips that list and can find the model on a different card.
func TestFitSkipsAnEngineGivingTheCardBack(t *testing.T) {
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"orchard"}]}`)
	}))
	defer catalog.Close()
	cfg := config.Config{Engine: []config.Engine{{Name: "one", GPU: "gpu0"}, {Name: "two", GPU: "gpu1"}}}
	st := &proto.Status{Engines: []proto.Engine{
		{Name: "one", URL: catalog.URL + "/one", Up: true},
		{Name: "two", URL: catalog.URL + "/two", Up: true},
	}}
	for _, state := range []string{"draining", "parking", "releasing", "active"} {
		st.Leases = []proto.Lease{{Engine: "one", Card: "gpu0", State: state}}
		want := "gpu1"
		if state == "active" {
			want = "gpu0"
		}
		got := listedBy(t.Context(), st, cfg, "orchard")
		if len(got) != 1 || got[0].GPU != want {
			t.Errorf("state %s: wanted the catalog on %s", state, want)
		}
	}
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

func readBoard(t *testing.T, url string) boardNode {
	t.Helper()
	resp := call(t, "GET", url+"/v1/berth/board", "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("board = %d", resp.StatusCode)
	}
	var n boardNode
	if err := json.NewDecoder(resp.Body).Decode(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Parking gives the card back. Once a lease is parked it can stay
// beside an active lease for hours without either one draining.
func TestBoardAfterParking(t *testing.T) {
	st := &proto.Status{GPUs: []proto.GPU{{Card: "gpu0", Scheduled: true}}}
	for _, tc := range []struct{ warm, other, want string }{
		{"parking", "", "draining"},
		{"parked", "", "held"},
		{"parked", "active", "held"},
		{"parked", "draining", "draining"},
	} {
		st.Leases = []proto.Lease{{Engine: "warm", Card: "gpu0", State: tc.warm}}
		if tc.other != "" {
			st.Leases = append(st.Leases, proto.Lease{Engine: "chat", Card: "gpu0", State: tc.other})
		}
		card := boardOf("box", st, nil, nil, nil, nil).Cards[0]
		if card.State != tc.want || card.Holders[0].State != tc.warm {
			t.Errorf("warm %s, chat %q: card = %s, want %s, holders = %v", tc.warm, tc.other, card.State, tc.want, card.Holders)
		}
	}
}

// The board is one node: its card with who holds it, and every engine with
// its state, what it can do, and its models.
func TestBoard(t *testing.T) {
	sock, _ := daemon(t)
	addr := freeAddr(t)
	t.Setenv("BERTH_GW_ENGINE", addr+",strata-model,300ms")
	g := &Gateway{Socket: sock, Ready: 10 * time.Second, Key: testKey, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Engines: []config.Engine{
			{Name: "strata", Type: "llamacpp", URL: "http://" + addr, Start: []string{os.Args[0]}, Serves: []string{"strata-model"}},
			{Name: "comfyui", Type: "comfyui", URL: "http://127.0.0.1:1", Start: []string{"false"}, Serves: []string{"sdxl"}, GUI: "https://box/"},
		}}
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()

	n := readBoard(t, srv.URL)
	if !n.Reachable || len(n.Cards) != 1 || n.Cards[0].State != "free" || len(n.Cards[0].Holders) != 0 {
		t.Fatalf("idle node = %+v", n)
	}

	resp := call(t, "POST", srv.URL+"/v1/berth/switch", `{"engine":"strata"}`)
	resp.Body.Close()
	until(t, "strata up on the board", func() bool {
		for _, e := range readBoard(t, srv.URL).Engines {
			if e.Name == "strata" && e.State == "up" {
				return true
			}
		}
		return false
	})

	n = readBoard(t, srv.URL)
	if c := n.Cards[0]; c.State != "held" || !reflect.DeepEqual(c.Holders, []guiHold{{Name: "strata", State: "active"}}) {
		t.Fatalf("held card = %+v", c)
	}
	want := []struct {
		name, state  string
		launch, stop bool
		models       []boardModel
	}{
		{"strata", "up", true, true, []boardModel{{ID: "strata-model"}}},
		{"comfyui", "offline", true, false, []boardModel{{ID: "sdxl"}}},
	}
	if len(n.Engines) != len(want) {
		t.Fatalf("engines = %+v", n.Engines)
	}
	for i, w := range want {
		e := n.Engines[i]
		if e.Name != w.name || e.State != w.state || e.Launch != w.launch || e.Stoppable != w.stop || !reflect.DeepEqual(e.Models, w.models) {
			t.Errorf("engine %d = %+v, want %+v", i, e, w)
		}
	}
}

// A stop by group names both cards. One pinned member makes the group
// unavailable for that action, whichever card the node reports first.
func TestBoardStopForAPartlyPinnedGroup(t *testing.T) {
	regular := proto.Lease{Card: "gpu0", Group: "garden", Engine: "oak", State: "active"}
	pinned := proto.Lease{Card: "gpu1", Group: "garden", Engine: "lime", State: "active", Pinned: true}
	rows := []guiRow{{Name: "garden"}, {Name: "oak"}}
	for _, ls := range [][]proto.Lease{{regular, pinned}, {pinned, regular}} {
		n := boardOf("box", &proto.Status{Leases: ls}, rows, nil, nil, nil)
		if n.Engines[0].Stoppable || !n.Engines[1].Stoppable {
			t.Errorf("with %s first, stoppable = group %t, oak %t, want false, true",
				ls[0].Card, n.Engines[0].Stoppable, n.Engines[1].Stoppable)
		}
	}
}

// boardOf reads the card's state and each model's loaded flag from berthd's
// status alone; berthd not answering leaves the cards unknown.
func TestBoardOf(t *testing.T) {
	gpu := []proto.GPU{{Index: 0, Name: "RTX 4090", Scheduled: true, Total: 24, Used: 23}}
	rows := []guiRow{{Name: "llama-swap", State: "up"}, {Name: "game", State: "offline"}}
	listed := map[string][]string{"llama-swap": {"qwen", "gemma"}}
	for _, c := range []struct {
		name      string
		node      *proto.Status
		card      string
		stoppable []bool
		loaded    []boardModel
		inFlight  map[loadKey]bool
		live      map[string]map[string]string
	}{
		{"unreachable", nil, "", []bool{false, false}, []boardModel{{ID: "qwen"}, {ID: "gemma"}}, nil, nil},
		{"held, one model ready", &proto.Status{GPUs: gpu,
			Leases:  []proto.Lease{{Engine: "llama-swap", Group: "qwen", State: "active"}},
			Engines: []proto.Engine{{Name: "llama-swap", Models: []proto.Model{{Name: "qwen", State: "ready"}, {Name: "gemma", State: "starting"}}}}},
			"held", []bool{true, false}, []boardModel{{ID: "qwen", Loaded: true}, {ID: "gemma", Loading: true}}, nil, nil},
		{"a switchboard load under way", &proto.Status{GPUs: gpu},
			"free", []bool{false, false}, []boardModel{{ID: "qwen"}, {ID: "gemma", Loading: true}}, map[loadKey]bool{{"llama-swap", "gemma"}: true}, nil},
		{"a load under way for a model already ready", &proto.Status{GPUs: gpu,
			Engines: []proto.Engine{{Name: "llama-swap", Models: []proto.Model{{Name: "qwen", State: "ready"}}}}},
			"free", []bool{false, false}, []boardModel{{ID: "qwen", Loaded: true}, {ID: "gemma"}}, map[loadKey]bool{{"llama-swap", "qwen"}: true}, nil},
		{"llama-swap's own read is newer than berthd's", &proto.Status{GPUs: gpu,
			Engines: []proto.Engine{{Name: "llama-swap", Models: []proto.Model{{Name: "gemma", State: "starting"}}}}},
			"free", []bool{false, false}, []boardModel{{ID: "qwen", Loading: true}, {ID: "gemma", Loaded: true}}, nil,
			map[string]map[string]string{"llama-swap": {"gemma": "ready", "qwen": "starting"}}},
		{"pinned game", &proto.Status{GPUs: gpu, Leases: []proto.Lease{{Engine: "game", State: "active", Pinned: true}}},
			"held", []bool{false, false}, []boardModel{{ID: "qwen"}, {ID: "gemma"}}, nil, nil},
		{"draining", &proto.Status{GPUs: gpu, Leases: []proto.Lease{{Engine: "llama-swap", State: "draining"}}},
			"draining", []bool{false, false}, []boardModel{{ID: "qwen"}, {ID: "gemma"}}, nil, nil},
		{"in a VM", &proto.Status{GPUs: gpu, Passthrough: &proto.Passthrough{State: proto.CardPassthrough}},
			"passthrough", []bool{false, false}, []boardModel{{ID: "qwen"}, {ID: "gemma"}}, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := boardOf("box", c.node, rows, listed, c.live, c.inFlight)
			if n.Reachable != (c.node != nil) {
				t.Fatalf("reachable = %v", n.Reachable)
			}
			if c.card == "" && len(n.Cards) != 0 || c.card != "" && (len(n.Cards) != 1 || n.Cards[0].State != c.card) {
				t.Fatalf("cards = %+v, want state %q", n.Cards, c.card)
			}
			for i, s := range c.stoppable {
				if n.Engines[i].Stoppable != s {
					t.Errorf("%s stoppable = %v, want %v", n.Engines[i].Name, n.Engines[i].Stoppable, s)
				}
			}
			if !reflect.DeepEqual(n.Engines[0].Models, c.loaded) {
				t.Errorf("models = %+v, want %+v", n.Engines[0].Models, c.loaded)
			}
		})
	}
}

// One lost reading contributes to the node's summary, but the other
// card still has a working probe and a model on it.
func TestBoardKeepsProbeErrorsOnTheirCard(t *testing.T) {
	st := &proto.Status{
		GPUs: []proto.GPU{
			{Card: "gpu0", Scheduled: true},
			{Card: "gpu1", Scheduled: true, ProbeErr: "no reading"},
		},
		Leases:   []proto.Lease{{Card: "gpu0", Engine: "chat", State: "active"}},
		ProbeErr: "gpu1: no reading",
	}
	check := func(first, second string) {
		t.Helper()
		cards := boardOf("box", st, nil, nil, nil, nil).Cards
		if len(cards) != 2 || cards[0].State != first || cards[1].State != second {
			t.Errorf("board cards = %+v, want %s and %s", cards, first, second)
		}
	}
	check("held", "probe-failed")
	// Older daemons report a node error without identifying the card.
	st.GPUs[1].ProbeErr = ""
	check("probe-failed", "probe-failed")
	st.ProbeErr = ""
	check("held", "free")
}

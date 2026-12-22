// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

// plants are the shapes a secret takes in a config file, a status or an
// event. Each %d numbers the field, and each carries the word "planted".
var plants = []string{
	"sk-planted%d",
	"planted%dAbCdEf0123456789",
	"http://planted%d:planted@127.0.0.1:8080/planted?key=planted#planted",
	"http://planted%d.example.net:8080",
	"planted%d.example.net:9799",
	"/home/planted%d/keys/planted.key",
	"--api-key planted%d",
	"API_KEY=planted%d",
	`held by "planted%d quoted words" and planted`,
	"engine[0]planted%d",
	"gpu0,planted%d",
	"0.7.0-planted%d",
	"(planted%d)",
	"planted%d-12",
	"NVIDIA planted%d",
	"queue planted%d",
	"`planted%d` 'planted' [planted] <planted>",
}

// plant fills every string v can hold, however deep, so a field added later
// is covered without a change here.
func plant(v reflect.Value, format string, n *int) {
	next := func() string { *n++; return fmt.Sprintf(format, *n) }
	switch v.Kind() {
	case reflect.String:
		v.SetString(next())
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		plant(v.Elem(), format, n)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			return
		}
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				plant(v.Field(i), format, n)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		plant(v.Index(0), format, n)
		plant(v.Index(1), format, n)
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		for range 2 {
			k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			plant(k, format, n)
			plant(e, format, n)
			v.SetMapIndex(k, e)
		}
		if v.Type() == reflect.TypeFor[map[string]string]() {
			v.SetMapIndex(reflect.ValueOf(config.MapFields[0]), reflect.ValueOf(next()))
		}
	case reflect.Bool:
		v.SetBool(true)
	}
}

func clean(t *testing.T, what, format string, out []byte) {
	t.Helper()
	if i := strings.Index(strings.ToLower(string(out)), "planted"); i >= 0 {
		t.Errorf("%s with %q leaks: %q", what, format, out[max(0, i-60):min(len(out), i+60)])
	}
}

func TestNoPlantedStringSurvives(t *testing.T) {
	for _, format := range plants {
		n := 0
		var cfg config.Config
		var st proto.Status
		plant(reflect.ValueOf(&cfg).Elem(), format, &n)
		plant(reflect.ValueOf(&st).Elem(), format, &n)
		events := make([]proto.Event, len(eventKinds)+1)
		for i := range events {
			plant(reflect.ValueOf(&events[i]).Elem(), format, &n)
			if i < len(eventKinds) {
				events[i].Kind = eventKinds[i]
			}
		}
		if n < 200 {
			t.Fatalf("only %d strings planted", n)
		}
		// Once with every name known, once with none.
		for _, names := range []*Names{NewNames(cfg, &st, events), NewNames(config.Config{}, nil, nil)} {
			b, err := names.Config(cfg)
			if err != nil {
				t.Fatal(err)
			}
			clean(t, "config", format, b)
			b, _ = json.Marshal(names.Status(&st))
			clean(t, "status", format, b)
			for _, e := range events {
				b, _ = json.Marshal(names.Event(e))
				clean(t, "event", format, b)
			}
		}
	}
}

// The parts of the wire a report carries as they are must hold numbers only:
// a string added to one of them would skip this package.
func TestSharedTypesCarryNoText(t *testing.T) {
	var walk func(reflect.Type, string)
	walk = func(ty reflect.Type, at string) {
		switch ty.Kind() {
		case reflect.Struct:
			if ty == reflect.TypeFor[time.Time]() {
				return
			}
			for i := range ty.NumField() {
				walk(ty.Field(i).Type, at+"."+ty.Field(i).Name)
			}
		case reflect.Pointer, reflect.Array, reflect.Slice:
			walk(ty.Elem(), at)
		case reflect.String, reflect.Map, reflect.Interface:
			t.Errorf("%s holds text: give it a type of its own in status.go", at)
		}
	}
	for _, ty := range []reflect.Type{reflect.TypeFor[proto.Host](), reflect.TypeFor[proto.Counters](), reflect.TypeFor[proto.EngineMetrics]()} {
		walk(ty, ty.Name())
	}
}

func TestEveryEventKindIsAllowed(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "../proto/proto.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	ast.Inspect(f, func(n ast.Node) bool {
		s, ok := n.(*ast.ValueSpec)
		if !ok || !strings.HasPrefix(s.Names[0].Name, "Ev") || len(s.Values) != 1 {
			return true
		}
		kind, err := strconv.Unquote(s.Values[0].(*ast.BasicLit).Value)
		if err != nil {
			t.Fatal(err)
		}
		seen++
		if !slices.Contains(eventKinds, kind) {
			t.Errorf("%s (%s) is missing from eventKinds", s.Names[0].Name, kind)
		}
		return true
	})
	if seen != len(eventKinds) {
		t.Errorf("proto has %d kinds, eventKinds %d", seen, len(eventKinds))
	}
}

// A report has to stay worth reading: Berth's own messages keep their sense.
func TestTextKeepsWhatBerthSays(t *testing.T) {
	cfg := config.Config{Engine: []config.Engine{{Name: "qwen"}, {Name: "qwen coder"}}}
	n := NewNames(cfg, nil, []proto.Event{{Engine: "sdxl"}})
	for in, want := range map[string]string{
		"resumed in 3.2 s":                                              "resumed in 3.2 s",
		"qwen coder lends 2048 MiB to qwen":                             "engine[1] lends 2048 MiB to engine[0]",
		"held by sdxl, pinned":                                          "held by other-1, pinned",
		"dial tcp 127.0.0.1:8080: connect: connection refused":          "dial tcp 127.0.0.1:8080: connect: connection refused",
		"python3 /home/me/train.py --key abc is":                        "[hidden] is",
		`engine[2] "x": url "http://a:b@h" must be http(s)://host:port`: "engine[2] [hidden]: url [hidden] must be http(s)://host:port",
		"qwen-12 stuck":                                                 "engine[0]-12 stuck",
		"card-qwenish is":                                               "[hidden] is",
	} {
		if got := n.Text(in); got != want {
			t.Errorf("Text(%q)\n got %q\nwant %q", in, got, want)
		}
	}
	if got := n.Lease("qwen coder-7"); got != "engine[1]-7" {
		t.Errorf("lease = %q", got)
	}
}

func TestAddressesKeepOnlyLoopbackAndPort(t *testing.T) {
	for in, want := range map[string]string{
		"http://127.0.0.1:8080":            "http://127.0.0.1:8080",
		"http://u:p@localhost:8080/v1?k=s": "http://localhost:8080/[hidden]",
		"https://box.example.net:8443":     "https://other-host:8443",
		"http://192.0.2.7":                 "http://other-host",
		"http://127.9.8.7:1":               "http://loopback:1",
		"ftp://127.0.0.1":                  Hidden,
		"nonsense":                         Hidden,
	} {
		if got := URL(in); got != want {
			t.Errorf("URL(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"0.0.0.0:9798": "0.0.0.0:9798", "[::1]:1": "[::1]:1", "192.0.2.7:1": "other-host:1", "x": Hidden} {
		if got := Addr(in); got != want {
			t.Errorf("Addr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCardAndVersionNames(t *testing.T) {
	for _, s := range []string{"NVIDIA GeForce RTX 4090", "NVIDIA GeForce RTX 4070 Ti SUPER", "NVIDIA RTX A6000", "NVIDIA A100-SXM4-80GB",
		"NVIDIA RTX PRO 6000 Blackwell Workstation Edition", "AMD Radeon RX 7900 XTX", "AMD RDNA3 (1002:744C)", "NVIDIA H100 PCIe"} {
		if got := GPUName(s); got != s {
			t.Errorf("GPUName(%q) = %q", s, got)
		}
	}
	for _, s := range []string{"0.7.0", "v0.7.0", "dev", "0.8.0-rc.1", "0.7.1-0.20261215213139-f8202d130781+dirty"} {
		if got := Version(s); got != s {
			t.Errorf("Version(%q) = %q", s, got)
		}
	}
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

// Package sdk runs the official OpenAI and Anthropic Go SDKs against the
// gateway. It is a module of its own, so Berth's go.mod never carries an SDK.
package sdk

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/broker"
	"github.com/T-Crypt/berth/internal/cli"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/gateway"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/procs"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/server"
)

const (
	nodeKey   = "berth-test-key-0123456789"
	model     = "m"
	engineEnv = "BERTH_SDK_ENGINE" // the address the fake engine binds
)

// The gateway starts an engine as `<itself> run ... -- <command>`, so this
// binary answers `run` with the real berth command and, with engineEnv set,
// is the engine.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "run" {
		os.Exit(cli.Run(cli.Env{Args: os.Args[1:], Out: os.Stdout, Err: os.Stderr, Version: "test"}))
	}
	if addr := os.Getenv(engineEnv); addr != "" {
		fmt.Fprintln(os.Stderr, http.ListenAndServe(addr, engine()))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

type emptyCard struct{}

func (emptyCard) Read(context.Context) (gpu.Snapshot, error) {
	return gpu.Snapshot{Total: 24 << 30, Free: 24 << 30, At: time.Now()}, nil
}

// serve is a gateway in front of a real broker, with live as the engines
// berthd sees running.
func serve(t *testing.T, live []proto.Engine, engines ...config.Engine) string {
	t.Helper()
	dir := t.TempDir()
	// `berth run` must not read this machine's own berth.toml or state.
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sock := filepath.Join(dir, "berth.sock")
	b := broker.New(broker.Config{Poll: 20 * time.Millisecond, DefaultWait: 10 * time.Second, Log: log}, emptyCard{}, procs.System{})
	ln, err := server.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go b.Run(ctx)
	extras := server.Extras{}
	if live != nil {
		extras.Engines = func() []proto.Engine { return live }
	}
	go func() { _ = server.Serve(ctx, ln, node.One(b), extras, log) }()
	// A hold drains the engines the gateway started before the daemon stops.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if l, err := b.Acquire(ctx, broker.Request{Engine: "test-cleanup", Priority: broker.Hold, Pinned: true, Wait: 10 * time.Second}, nil); err == nil {
			l.Release()
		}
	})
	g := &gateway.Gateway{Socket: sock, Key: nodeKey, Ready: 10 * time.Second, Log: log, Engines: engines}
	gw := httptest.NewServer(g.Handler())
	t.Cleanup(gw.Close)
	return gw.URL
}

// warm is a gateway whose engine berthd already sees running.
func warm(t *testing.T) string {
	srv := httptest.NewServer(engine())
	t.Cleanup(srv.Close)
	return serve(t, []proto.Engine{{Name: "e", Type: "custom", URL: srv.URL, Up: true, State: "up"}},
		config.Engine{Name: "e", Type: "custom", URL: srv.URL, Serves: []string{model}})
}

// cold is a gateway that has to start its engine for the first request, so a
// stream gets its headers before the engine is up.
func cold(t *testing.T) string {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	return serve(t, nil, config.Engine{Name: "e", Type: "custom", URL: "http://" + addr,
		Start: []string{"env", engineEnv + "=" + addr, exe}, Serves: []string{model}})
}

// broken is a gateway whose engine runs out of GPU memory as it starts.
func broken(t *testing.T) string {
	return serve(t, nil, config.Engine{Name: "e", Type: "custom", URL: "http://" + freeAddr(t),
		Start: []string{"sh", "-c", "echo 'CUDA error: out of memory' >&2; exit 1"}, Serves: []string{model}})
}

// behindFallback is a gateway whose engine never answers and whose fallback
// does, so a stream opens with the gateway's own SSE comment.
func behindFallback(t *testing.T) string {
	srv := httptest.NewServer(engine())
	t.Cleanup(srv.Close)
	return serve(t, nil,
		config.Engine{Name: "e", Type: "custom", URL: "http://" + freeAddr(t), Start: []string{"sleep", "60"},
			Serves: []string{model}, Fallback: "cpu", FallbackAfter: config.Duration{Duration: 50 * time.Millisecond}, FallbackModel: "cpu-m"},
		config.Engine{Name: "cpu", Type: "custom", URL: srv.URL, Serves: []string{"cpu-m"}})
}

// up runs f against an engine that is running and one the request starts.
func up(t *testing.T, f func(t *testing.T, url string)) {
	t.Run("warm", func(t *testing.T) { f(t, warm(t)) })
	t.Run("cold", func(t *testing.T) { f(t, cold(t)) })
}

// freeAddr is below the ephemeral range, so no socket takes it by chance
// before the engine binds.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 200 {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 20000+rand.IntN(12000)))
		if err != nil {
			continue
		}
		ln.Close()
		return ln.Addr().String()
	}
	t.Fatal("no free loopback port")
	return ""
}

// What a prompt makes the fake engine do.
const (
	sayRefuse = "refuse" // answer 400 in the route's error shape
	sayDrop   = "drop"   // close the connection before any answer
)

// engine is a fake inference engine that answers each route with the wire
// format its API documents: one tool call, weather({"city":"Oslo"}).
func engine() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"object":"list","data":[{"id":%q,"object":"model"}]}`, model)
	})
	for path, a := range answers {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			body := string(b)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(body, sayDrop):
				panic(http.ErrAbortHandler)
			case strings.Contains(body, sayRefuse):
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, a.refusal)
			case strings.Contains(body, `"stream":true`):
				w.Header().Set("Content-Type", "text/event-stream")
				for _, ev := range a.stream {
					fmt.Fprint(w, ev+"\n\n")
					_ = http.NewResponseController(w).Flush()
				}
			default:
				fmt.Fprint(w, a.whole)
			}
		})
	}
	return mux
}

type answer struct {
	whole, refusal string
	stream         []string
}

const (
	openaiRefusal    = `{"error":{"message":"bad sampler","type":"invalid_request_error","param":null,"code":"bad_sampler"}}`
	anthropicRefusal = `{"type":"error","error":{"type":"invalid_request_error","message":"bad sampler"}}`
)

// named renders an SSE event whose name repeats its JSON type.
func named(typ, rest string) string {
	return fmt.Sprintf("event: %s\ndata: {\"type\":%q%s}", typ, typ, rest)
}

var answers = map[string]answer{
	"/v1/chat/completions": {
		whole: `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls",
			"message":{"role":"assistant","content":"Checking.","tool_calls":[{"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Oslo\"}"}}]}}],
			"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`,
		refusal: openaiRefusal,
		stream: []string{
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Checking."}}]}`,
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":"}}]}}]}`,
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Oslo\"}"}}]}}]}`,
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		},
	},
	"/v1/embeddings": {
		whole:   `{"object":"list","model":"m","data":[{"object":"embedding","index":0,"embedding":[0.5,-0.25]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`,
		refusal: openaiRefusal,
	},
	"/v1/responses": {
		whole: `{"id":"r1","object":"response","created_at":1,"status":"completed","model":"m","output":[
			{"type":"function_call","id":"fc_1","call_id":"call_1","name":"weather","arguments":"{\"city\":\"Oslo\"}","status":"completed"}]}`,
		refusal: openaiRefusal,
		stream: []string{
			named("response.created", `,"sequence_number":0,"response":{"id":"r1","object":"response","status":"in_progress","output":[]}`),
			named("response.function_call_arguments.delta", `,"sequence_number":1,"item_id":"fc_1","output_index":0,"delta":"{\"city\":"`),
			named("response.function_call_arguments.delta", `,"sequence_number":2,"item_id":"fc_1","output_index":0,"delta":"\"Oslo\"}"`),
			named("response.completed", `,"sequence_number":3,"response":{"id":"r1","object":"response","status":"completed","output":[]}`),
		},
	},
	"/v1/messages": {
		whole: `{"id":"msg_1","type":"message","role":"assistant","model":"m","stop_reason":"tool_use","stop_sequence":null,
			"content":[{"type":"text","text":"Checking."},{"type":"tool_use","id":"toolu_1","name":"weather","input":{"city":"Oslo"}}],
			"usage":{"input_tokens":5,"output_tokens":7}}`,
		refusal: anthropicRefusal,
		stream: []string{
			named("message_start", `,"message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":1}}`),
			named("content_block_start", `,"index":0,"content_block":{"type":"text","text":""}`),
			named("ping", ""),
			named("content_block_delta", `,"index":0,"delta":{"type":"text_delta","text":"Checking."}`),
			named("content_block_stop", `,"index":0`),
			named("content_block_start", `,"index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"weather","input":{}}`),
			named("content_block_delta", `,"index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}`),
			named("content_block_delta", `,"index":1,"delta":{"type":"input_json_delta","partial_json":"\"Oslo\"}"}`),
			named("content_block_stop", `,"index":1`),
			named("message_delta", `,"delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":7}`),
			named("message_stop", ""),
		},
	},
	"/v1/messages/count_tokens": {whole: `{"input_tokens":5}`, refusal: anthropicRefusal},
}

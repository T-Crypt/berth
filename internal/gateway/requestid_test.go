// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/T-Crypt/berth/internal/config"
)

// callID is call with an X-Request-ID.
func callID(t *testing.T, method, url, body, id string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testKey)
	req.Header.Set("X-Request-ID", id)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// Refusals, unknown routes and plain answers on all three ports carry one
// fresh ID each.
func TestEveryResponseCarriesARequestID(t *testing.T) {
	sock, _ := daemon(t)
	g := &Gateway{Socket: sock, Key: testKey, Log: slogDiscard()}
	seen := map[string]bool{}
	for _, tc := range []struct {
		name         string
		h            http.Handler
		method, path string
		header, val  string
		body         string
		status       int
	}{
		{"no key", g.Handler(), "GET", "/v1/models", "", "", "", 401},
		{"browser origin", g.Handler(), "GET", "/v1/models", "Origin", "http://evil.example", "", 403},
		{"models", g.Handler(), "GET", "/v1/models", "x-api-key", testKey, "", 200},
		{"no route", g.Handler(), "GET", "/nope", "x-api-key", testKey, "", 404},
		{"wrong method", g.Handler(), "GET", "/v1/chat/completions", "x-api-key", testKey, "", 405},
		{"bad body", g.Handler(), "POST", "/v1/messages", "x-api-key", testKey, "{", 400},
		{"unknown model", g.Handler(), "POST", "/v1/chat/completions", "x-api-key", testKey, `{"model":"nope"}`, 404},
		{"gui", g.GUIHandler(), "GET", "/gui/", "", "", "", 200},
		{"comfyui port", g.ComfyUIHandler(), "GET", "/", "", "", "", 404},
	} {
		r := httptest.NewRequest(tc.method, "http://127.0.0.1"+tc.path, strings.NewReader(tc.body))
		if tc.header != "" {
			r.Header.Set(tc.header, tc.val)
		}
		w := httptest.NewRecorder()
		tc.h.ServeHTTP(w, r)
		ids := w.Result().Header.Values("X-Request-ID")
		if w.Code != tc.status || len(ids) != 1 || !safeRequestID.MatchString(ids[0]) || seen[ids[0]] {
			t.Errorf("%s: status %d, IDs %q; want %d and one new ID", tc.name, w.Code, ids, tc.status)
			continue
		}
		seen[ids[0]] = true
	}
}

// A client's own ID is kept only when it is one short, safe value.
func TestInboundRequestID(t *testing.T) {
	h := withRequestID(http.NotFoundHandler())
	for _, tc := range []struct {
		in   []string
		keep bool
	}{
		{[]string{"3f2b8c1e-0d4e-4a7b-9c55-6f1f0a2b3c4d"}, true},
		{[]string{"req_01.A"}, true},
		{[]string{strings.Repeat("a", 64)}, true},
		{[]string{strings.Repeat("a", 65)}, false},
		{[]string{""}, false},
		{[]string{"a b"}, false},
		{[]string{"a\nlevel=ERROR msg=forged"}, false},
		{[]string{"a\n"}, false},
		{[]string{`a"b`}, false},
		{[]string{"a\x1b[31m"}, false},
		{[]string{"é"}, false},
		{[]string{"one", "two"}, false},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header["X-Request-Id"] = tc.in
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		got := w.Result().Header.Values("X-Request-ID")
		if len(got) != 1 || !safeRequestID.MatchString(got[0]) || (got[0] == tc.in[0]) != tc.keep {
			t.Errorf("inbound %q: got %q, keep = %v", tc.in, got, tc.keep)
		}
	}
}

// The engine receives the client's ID, and the client reads that one value
// even when the engine answers with an ID of its own.
func TestRequestIDReachesTheEngineOnce(t *testing.T) {
	saw := make(chan []string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":[{"id":"m"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		saw <- r.Header.Values("X-Request-ID")
		w.Header().Set("X-Request-ID", "engine-own")
		if r.Header.Get("Expect") != "" {
			// ReverseProxy clears the response headers after a relayed 1xx.
			w.WriteHeader(http.StatusContinue)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	gw, _ := keyGateway(t, config.Engine{Name: "e", Type: "custom", URL: srv.URL, Serves: []string{"m"}})
	for _, expect := range []string{"", "100-continue"} {
		req, _ := http.NewRequest("POST", gw.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+testKey)
		req.Header.Set("X-Request-ID", "client-1")
		if expect != "" {
			req.Header.Set("Expect", expect)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		readAll(resp)
		if got := resp.Header.Values("X-Request-ID"); resp.StatusCode != 200 || len(got) != 1 || got[0] != "client-1" {
			t.Errorf("Expect %q: status %d, client saw %q, want client-1 once", expect, resp.StatusCode, got)
		}
		if got := <-saw; len(got) != 1 || got[0] != "client-1" {
			t.Errorf("Expect %q: the engine saw %q", expect, got)
		}
	}
}

// A websocket through ComfyUI's port has one ID too: its 101 answer does not
// go through WriteHeader.
func TestRequestIDOnAWebsocket(t *testing.T) {
	addr := freeAddr(t)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	comfy := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" {
			fmt.Fprint(w, `{}`)
			return
		}
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		fmt.Fprint(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nX-Request-ID: engine-own\r\n\r\n")
	})}
	go func() { _ = comfy.Serve(ln) }()
	defer comfy.Close()
	sock, _ := daemon(t)
	g := &Gateway{Socket: sock, Key: testKey, Log: slogDiscard(),
		Engines: []config.Engine{{Name: "comfyui", Type: "comfyui", URL: "http://" + addr}}}
	gw := httptest.NewServer(g.ComfyUIHandler())
	defer gw.Close()
	c, err := net.Dial("tcp", gw.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "GET /ws HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nX-Request-ID: ws-1\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.Header.Values("X-Request-ID"); resp.StatusCode != 101 || len(got) != 1 || got[0] != "ws-1" {
		t.Fatalf("status %d, IDs %q", resp.StatusCode, got)
	}
}

// Every line the gateway logs for a request has its ID: a start that
// crashes, for a plain and a streaming client, and an engine that drops the
// connection.
func TestRequestIDInEveryLogLine(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":[{"id":"drops"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, tc := range []struct {
		name, body string
		status     int
		want       []string
	}{
		{"crash", `{"model":"bad"}`, 503, []string{"gateway starting engine", "gateway engine exited", "gateway start cooling down", "gateway start failed"}},
		{"crash while streaming", `{"model":"bad","stream":true}`, 200, []string{"gateway starting engine", "gateway start failed"}},
		{"engine drops the connection", `{"model":"drops"}`, 502, []string{"gateway proxy failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock, _ := daemon(t)
			log := &syncBuf{}
			g := &Gateway{Socket: sock, Ready: 5 * time.Second, Key: testKey, Log: slog.New(slog.NewTextHandler(log, nil)),
				Engines: []config.Engine{
					{Name: "bad", URL: "http://" + freeAddr(t), Start: []string{"sh", "-c", "exit 1"}, Serves: []string{"bad"}},
					{Name: "drops", URL: srv.URL, Serves: []string{"drops"}}}}
			gw := httptest.NewServer(g.Handler())
			defer gw.Close()
			resp := callID(t, "POST", gw.URL+"/v1/chat/completions", tc.body, "op-42")
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if got := resp.Header.Values("X-Request-ID"); resp.StatusCode != tc.status || len(got) != 1 || got[0] != "op-42" {
				t.Fatalf("status %d, IDs %q", resp.StatusCode, got)
			}
			out := log.String()
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q line in:\n%s", w, out)
				}
			}
			for line := range strings.Lines(out) {
				if !strings.Contains(line, "request_id=op-42") {
					t.Errorf("line without the ID: %s", line)
				}
			}
		})
	}
}

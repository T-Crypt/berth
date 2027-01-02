// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

// Package gateway is `berth gateway`: one local port in front of every
// engine on the node. A request names a model; the gateway finds the engine
// that serves it, starts that engine under a lease if it is not running
// (draining the holder like any other request), waits until it answers, and
// proxies the request to it, streaming. Engines keep their own ports, and
// stay leased when called directly.
//
// The gateway can load models, so every request must carry the node's API
// key as a bearer token, name a loopback Host (DNS rebinding) and come from no
// browser origin (a page cannot forge the key, and is refused before it is
// even asked for).
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/T-Crypt/berth/internal/apikey"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/fit"
	"github.com/T-Crypt/berth/internal/host"
	"github.com/T-Crypt/berth/internal/node"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/runner"
	"github.com/T-Crypt/berth/internal/server"
	"github.com/T-Crypt/berth/internal/swapcost"
)

type Gateway struct {
	Socket  string          // the node's berthd socket
	Engines []config.Engine // configured engines; those with Start can be started on demand
	Ready   time.Duration   // how long a start may wait for a berth and then to answer; 0 = 10 min
	Key     string          // the node's API key; required on every request
	// AllowHosts are extra Host names the loopback gateway answers to: the name a
	// same-machine reverse proxy (tailscale serve) forwards. The listener stays on
	// loopback and the key and Origin checks still apply.
	AllowHosts []string
	Log        *slog.Logger
	Client     *http.Client
	// HeadroomFloor is the RAM kept for the rest of the machine on a cold
	// start; 0 = DefaultHeadroomFloor.
	HeadroomFloor uint64
	// MemAvailable is RAM available in bytes plus whether the box reports
	// it; nil reads the live machine. Tests inject a fake here.
	MemAvailable func() (avail uint64, ok bool)
	// MemPressure is PSI memory "full avg10": the percent of the last 10 s
	// in which every task stalled on memory, plus whether the box reports
	// it; nil reads the live machine. Tests inject a fake here.
	MemPressure func() (pct float64, ok bool)
	// Prefetch asks the kernel to read one file into the page cache while a
	// start waits for the card; nil uses pagecache.Prefetch. Tests inject a
	// fake here.
	Prefetch func(path string) error
	// StateFile records the engines this gateway started as their own
	// processes, so the next gateway adopts the ones still running
	// instead of starting them again. Empty disables the record.
	StateFile string
	// DeferredFile keeps the ComfyUI jobs queued while the card was out of
	// reach (on_busy = "queue"), so they survive a gateway restart. Empty
	// keeps them in memory only.
	DeferredFile string
	// CostFile is where the gateway's book of measured switch times
	// lives, so the times survive a restart of the gateway. Empty keeps
	// the book in memory only.
	CostFile string
	// ConfigPath is the berth.toml the spawned runs read their entry's
	// park settings from (the park hook is not a flag).
	ConfigPath string
	// LogMax caps an engine's log file before it starts over; 0 = 64 MiB.
	LogMax int64
	// Harbor is the harbor's base URL as a browser reaches it. The gui
	// plane's index (/gui/ and /) then redirects to its SWITCH tab, which is
	// the board; empty keeps the index page. The per-engine wake pages and
	// /gui/state answer either way.
	Harbor string
	// Peers are other nodes' gateways on the tailnet. A model no engine
	// here serves goes to the first peer that lists it; none = this node
	// alone.
	Peers []Peer

	mu         sync.Mutex
	deferred   *deferredBook       // loaded on first use from DeferredFile
	submitting atomic.Bool         // a submit of the queued ComfyUI jobs is running
	running    map[string]*started // engines this gateway started, by name
	failed     map[string]*failure // engines whose last start died before answering
	lists      map[string]cached   // engine URL -> its /v1/models, briefly cached
	wakes      map[string]*wake    // the wake page's last start, by engine name
	loads      map[loadKey]bool    // the models a load from the switchboard is under way for

	adoptOnce sync.Once
	stateMu   sync.Mutex
	records   map[string]engineRec // the run processes still going, by engine name

	logOnce sync.Once
	logDir  string
	logErr  error // one engineLogs() decision per gateway

	costOnce sync.Once
	costs    *swapcost.Book
	costMu   sync.Mutex // one book access at a time: Record and Save together, Estimate undivided
}

type started struct {
	exited   chan struct{}
	code     int
	stderr   *lockedBuf // berth run's own lines: granted, waiting, draining
	output   *tailBuf   // the tail of the engine's own stdout and stderr
	answered bool       // the engine answered at least once (under g.mu)
	why      *startError

	// The switch cost of a start this gateway ran: the engine's position
	// when the start was decided, when its run printed its grant, and
	// whether the sample went into the book. All three under g.mu; pos
	// is set before the run spawns, so a grant the follower sees always
	// has somewhere to land.
	pos      *position
	grantAt  time.Time
	recorded bool

	// The requests waiting on this start, and what ends it when the last
	// one leaves while it is still in line for the card. Under g.mu.
	waiters   int
	proc      *os.Process // the run process, once it is started
	withdrawn bool
}

// failure is an engine whose start died before it answered. A start that
// fails the same way every time (a bad config, a card too full for it) is
// not run again on every client retry: for a while the gateway answers with
// the cause at once instead of paying another cold start to learn it again.
type failure struct {
	err   *startError
	n     int       // failed starts in a row
	until time.Time // no new start before this
}

// startCooldown is the pause after the first failed start; each failure in
// a row doubles it, up to maxStartCooldown. A start that answers clears it.
const (
	startCooldown    = 15 * time.Second
	maxStartCooldown = 5 * time.Minute
)

func cooldown(n int) time.Duration {
	d := startCooldown
	for i := 1; i < n && d < maxStartCooldown; i++ {
		d *= 2
	}
	return min(d, maxStartCooldown)
}

// DefaultHeadroomFloor is the RAM kept for the rest of the machine on a
// cold start, by the gateway's guard and by the park admission alike: a
// start that would leave less than this available is refused instead of
// risking system-oomd. Tunable per gateway via HeadroomFloor.
const DefaultHeadroomFloor = 2 << 30

// guardDecision is what the cold-start headroom guard decided, and why.
// The handler only maps allow/deny to HTTP; the reason lives here.
type guardDecision struct {
	allow bool
	code  string // set on deny, e.g. "no_headroom"
	msg   string
	avail uint64 // RAM available when decided
	need  uint64 // engine estimate plus the floor
}

// decideGuard is pure: deny when starting an engine estimated at estimate
// would leave less than floor available. A zero estimate (an engine with
// no configured footprint) allows: refusing on unknown data strands users.
func decideGuard(avail, floor, estimate uint64) guardDecision {
	if estimate == 0 {
		return guardDecision{allow: true, avail: avail}
	}
	need := estimate + floor
	if avail < need {
		return guardDecision{
			allow: false,
			code:  "no_headroom",
			msg: fmt.Sprintf("only %s RAM available, the engine needs %s plus a %s floor",
				server.MiB(avail), server.MiB(estimate), server.MiB(floor)),
			avail: avail,
			need:  need,
		}
	}
	return guardDecision{allow: true, avail: avail, need: need}
}

type cached struct {
	at     time.Time
	models []string
}

func (g *Gateway) client() *http.Client {
	if g.Client != nil {
		return g.Client
	}
	return &http.Client{Timeout: 5 * time.Second}
}

func (g *Gateway) log() *slog.Logger {
	if g.Log != nil {
		return g.Log
	}
	return slog.Default()
}

// Handler serves the OpenAI-compatible surface, the Anthropic and Responses
// APIs, plus the ComfyUI passthrough: /prompt queues a workflow (starting
// ComfyUI under a lease when it is down), while /ws /queue /history /view
// /upload and the read-only /system_stats and /object_info proxy to a
// running ComfyUI.
func (g *Gateway) Handler() http.Handler {
	g.adoptOnce.Do(g.adopt)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", g.models)
	mux.HandleFunc("GET /cards/{card}/v1/models", g.onCard(g.models))
	mux.HandleFunc("GET /v1/berth/wait", g.wait)
	mux.HandleFunc("GET /cards/{card}/v1/berth/wait", g.onCard(g.wait))
	mux.HandleFunc("GET /v1/berth/cost", g.cost)
	mux.HandleFunc("POST /v1/berth/plan", g.plan)
	mux.HandleFunc("GET /v1/berth/board", g.board)
	mux.HandleFunc("POST /v1/berth/switch", g.apiSwitch)
	mux.HandleFunc("POST /v1/berth/stop", g.apiStop)
	mux.HandleFunc("POST /v1/berth/batch", g.apiBatch)
	mux.HandleFunc("POST /v1/berth/yield", g.apiYield)
	mux.HandleFunc("POST /v1/berth/load", g.apiLoad)
	mux.HandleFunc("GET /v1/berth/schedule", g.scheduleRead)
	mux.HandleFunc("POST /v1/berth/schedule", g.scheduleBook)
	mux.HandleFunc("PATCH /v1/berth/schedule/{id}", g.scheduleMove)
	mux.HandleFunc("DELETE /v1/berth/schedule/{id}", g.scheduleCancel)
	// Every route here names its model in the body, so the request goes
	// to the engine unchanged: the engine answers, or answers its own 404.
	for _, p := range []string{"/v1/chat/completions", "/v1/completions", "/v1/embeddings",
		"/v1/messages", "/v1/messages/count_tokens", "/v1/responses"} {
		mux.HandleFunc("POST "+p, g.forward)
		mux.HandleFunc("POST /cards/{card}"+p, g.onCard(g.forward))
	}
	mux.HandleFunc("POST /prompt", func(w http.ResponseWriter, r *http.Request) { g.comfyPrompt(w, r, false) })
	mux.HandleFunc("/ws", g.comfyProxy)
	mux.HandleFunc("/queue", g.comfyProxy)
	mux.HandleFunc("GET /system_stats", g.comfyProxy)
	mux.HandleFunc("GET /object_info", g.comfyProxy)
	mux.HandleFunc("GET /object_info/", g.comfyProxy)
	mux.HandleFunc("/history/", g.comfyProxy)
	mux.HandleFunc("/view", g.comfyProxy)
	mux.HandleFunc("/upload/", g.comfyProxy)
	return withRequestID(g.guard(mux))
}

// guard admits a request only with the key, a loopback Host and no Origin.
// OpenAI clients send no Origin; browsers always do on a cross-site POST.
func (g *Gateway) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropic := anthropicPath(r.URL.Path)
		switch {
		case !loopbackHost(r.Host) && !g.allowedHost(r.Host):
			apiErrorFor(w, http.StatusForbidden, "", "call the gateway at 127.0.0.1 or localhost", anthropic)
		case r.Header.Get("Origin") != "":
			apiErrorFor(w, http.StatusForbidden, "", "the gateway does not answer browser pages", anthropic)
		case !apikey.Bearer(r.Header.Get("Authorization"), g.Key) && !apikey.XAPIKey(r.Header.Get("x-api-key"), g.Key):
			w.Header().Set("WWW-Authenticate", `Bearer realm="berth"`)
			apiErrorFor(w, http.StatusUnauthorized, "", "send the node's API key as a bearer token or in x-api-key (`berth key` prints it)", anthropic)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// allowedHost reports whether host, port stripped, is one of AllowHosts.
func (g *Gateway) allowedHost(host string) bool {
	name := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		name = hh
	}
	for _, a := range g.AllowHosts {
		if a != "" && strings.EqualFold(name, a) {
			return true
		}
	}
	return false
}

func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// target is where a model's requests go, and how to start it if it is down.
type target struct {
	url    string
	engine *config.Engine // set when the gateway may start it
	live   bool           // an engine already answering lists the model
}

// engineEntry is the configured entry behind a target: the one the
// gateway may start it when that is set, otherwise the entry whose url
// is the target's (an already-running configured engine). A discovered
// engine has no entry.
func (g *Gateway) engineEntry(t target) *config.Engine {
	if t.engine != nil {
		return t.engine
	}
	want := strings.TrimRight(t.url, "/")
	for i := range g.Engines {
		if strings.TrimRight(g.Engines[i].URL, "/") == want {
			return &g.Engines[i]
		}
	}
	return nil
}

// engineAuth is the Authorization a proxied request to the engine
// carries: the engine's own key when it has one, none otherwise. The
// client's node key is a credential for this gateway and goes no
// further: the engine, its logs and any proxy in front of it would see
// it. That holds for x-api-key too, which an Anthropic client sends in
// place of the bearer. A credential that will not resolve sends nothing
// and logs one WARN line naming the engine and the error, never the key.
func (g *Gateway) engineAuth(entry *config.Engine, r *http.Request) {
	r.Header.Del("Authorization")
	r.Header.Del("x-api-key")
	if entry == nil {
		return
	}
	key, err := entry.APIKey()
	if err != nil {
		g.logFor(r.Context()).Warn("engine key not resolved", "engine", entry.Name, "err", err)
		return
	}
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
}

// live is every engine the node reads that is up, configured or discovered.
func (g *Gateway) live() []proto.Engine {
	if st := g.nodeStatus(); st != nil {
		return st.Engines
	}
	return nil
}

// nodeStatus is berthd's whole view, or nil when it does not answer.
func (g *Gateway) nodeStatus() *proto.Status {
	conn, raw, err := server.Dial(g.Socket)
	if err != nil {
		return nil
	}
	defer raw.Close()
	if conn.Send(proto.Msg{Op: proto.OpStatus}) != nil {
		return nil
	}
	m, err := conn.Recv()
	if err != nil {
		return nil
	}
	return m.Status
}

// listed is what an engine's own /v1/models says it can serve. llama-swap and
// Ollama list every model they can load, not only the loaded ones, which is
// what lets them answer for a cold model themselves.
func (g *Gateway) listed(ctx context.Context, base string) []string {
	g.mu.Lock()
	if c, ok := g.lists[base]; ok && time.Since(c.at) < 30*time.Second {
		g.mu.Unlock()
		return c.models
	}
	g.mu.Unlock()
	out := ListModels(ctx, g.client(), base)
	if out == nil {
		return nil
	}
	g.mu.Lock()
	if g.lists == nil {
		g.lists = map[string]cached{}
	}
	g.lists[base] = cached{time.Now(), out}
	g.mu.Unlock()
	return out
}

// ListModels is the model names an engine's /v1/models lists, nil when it
// does not answer with a list. A GET there loads nothing.
func ListModels(ctx context.Context, c *http.Client, base string) []string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/v1/models", nil)
	if err != nil {
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var r struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&r) != nil {
		return nil
	}
	out := make([]string, 0, len(r.Data))
	for _, d := range r.Data {
		out = append(out, d.ID)
	}
	return out
}

// onCard serves a /cards/{card}/v1/... route: the card is named by its
// name or PCI address, the path the engine sees loses the prefix, and the
// handler finds the card's name under PathValue("card").
func (g *Gateway) onCard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("card")
		st := g.nodeStatus()
		if st == nil {
			apiErrorFor(w, http.StatusServiceUnavailable, "no_berth", "berthd is not answering, so the gateway cannot tell which card "+key+" is", anthropicPath(r.URL.Path))
			return
		}
		cards := node.CardsOf(st, key)
		if len(cards) != 1 {
			var names []string
			for _, c := range st.GPUs {
				if c.Scheduled {
					names = append(names, c.Card)
				}
			}
			apiErrorFor(w, http.StatusNotFound, "", fmt.Sprintf("no card %s on this node (cards: %s)", key, strings.Join(names, ", ")), anthropicPath(r.URL.Path))
			return
		}
		r.SetPathValue("card", cards[0])
		r.URL.Path = r.URL.Path[strings.Index(r.URL.Path, "/v1/"):]
		r.URL.RawPath = ""
		h(w, r)
	}
}

// engineOn is whether the engine runs on the card named card; "" (no card
// asked) takes every engine. An engine berthd sees that has no entry in
// berth.toml is on no card the gateway knows.
func (g *Gateway) engineOn(st *proto.Status, name, card string) bool {
	if card == "" {
		return true
	}
	e := g.engineByName(name)
	return e != nil && st != nil && slices.Contains(node.CardsOf(st, e.GPU), card)
}

// resolve finds the engine for model, on card when one is named: an engine
// that is up and lists it first (it loads the model itself, under its own
// leases), else a configured engine that serves it and can be started.
func (g *Gateway) resolve(ctx context.Context, model, card string) (target, bool) {
	st := g.nodeStatus()
	for _, e := range g.live() {
		// A parked engine answers its list with the weights in RAM; the
		// resume, not the list, says when it may be proxied.
		if e.Up && g.engineOn(st, e.Name, card) && !fit.Parked(st, e.Name) && !fit.Leaving(st, e.Name) {
			t := target{url: e.URL, live: true}
			name := model
			if entry := g.engineEntry(t); entry != nil && entry.Aliases[model] != "" {
				name = entry.Aliases[model]
			}
			if slices.Contains(g.listed(ctx, e.URL), name) {
				return t, true
			}
		}
	}
	var serving []*config.Engine
	for i := range g.Engines {
		if e := &g.Engines[i]; g.engineOn(st, e.Name, card) && (slices.Contains(e.Serves, model) || e.Aliases[model] != "") {
			serving = append(serving, e)
		}
	}
	if len(serving) == 0 {
		return target{}, false
	}
	// One engine per card serves the model: the cheapest path to a card
	// wins, and berth.toml's order breaks a tie.
	e := fit.Rank(st, serving, nil)[0].Entry
	return target{url: e.URL, engine: e}, true
}

// notServed is the 404 for a model no engine serves, on card when one is
// named. It uses the route's error shape.
func notServed(w http.ResponseWriter, model, card string, anthropic bool) {
	if card == "" {
		apiErrorFor(w, http.StatusNotFound, "", fmt.Sprintf("no engine on this node serves %q (GET /v1/models lists what does)", model), anthropic)
		return
	}
	apiErrorFor(w, http.StatusNotFound, "", fmt.Sprintf("no engine on %s serves %q (GET /cards/%s/v1/models lists what does)", card, model, card), anthropic)
}

func (g *Gateway) catalog(ctx context.Context, card string) []string {
	st := g.nodeStatus()
	seen := map[string]bool{}
	for _, e := range g.live() {
		if e.Up && g.engineOn(st, e.Name, card) {
			for _, m := range g.listed(ctx, e.URL) {
				seen[m] = true
			}
		}
	}
	for _, e := range g.Engines {
		if !g.engineOn(st, e.Name, card) {
			continue
		}
		for alias := range e.Aliases {
			seen[alias] = true
		}
		for _, m := range e.Serves {
			seen[m] = true
		}
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list", Data: []model{}}
	local := g.catalog(r.Context(), r.PathValue("card"))
	for _, m := range local {
		out.Data = append(out.Data, model{ID: m, Object: "model", OwnedBy: "berth"})
	}
	// A plain /v1 list adds what the peers serve and this node does not,
	// owned by the peer; a card's list and a peer's own ask stay local.
	if r.PathValue("card") == "" && r.Header.Get(hopHeader) == "" {
		seen := map[string]bool{}
		for _, m := range local {
			seen[m] = true
		}
		for _, p := range g.Peers {
			for _, m := range g.peerList(r.Context(), p) {
				if !seen[m] {
					seen[m] = true
					out.Data = append(out.Data, model{ID: m, Object: "model", OwnedBy: p.Name})
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func apiError(w http.ResponseWriter, code int, msg string) {
	apiErrorCode(w, code, "", msg)
}

// anthropicPath is true for the routes an Anthropic client calls, including
// the /cards/{card} forms. Those routes turn an error into the shape an
// Anthropic client reads.
func anthropicPath(path string) bool {
	return strings.HasSuffix(path, "/v1/messages") || strings.HasSuffix(path, "/v1/messages/count_tokens")
}

// anthropicErrorType maps a berth status and reason code to an Anthropic error
// type. no_berth, not_ready and outranked mean the engine could not start yet,
// which overloaded_error says; the other statuses have their own types.
func anthropicErrorType(status int, code string) string {
	switch {
	case code == "no_berth" || code == "not_ready" || code == "outranked":
		return "overloaded_error"
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case status == http.StatusBadRequest:
		return "invalid_request_error"
	default:
		return "api_error"
	}
}

// anthropicMessage keeps the berth reason code in the message text, since the
// Anthropic error body has no code field.
func anthropicMessage(code, msg string) string {
	if code != "" {
		return msg + " (berth code: " + code + ")"
	}
	return msg
}

// anthropicError is the Anthropic-shaped error body: {"type":"error",
// "error":{"type":...,"message":...}}. The status stays berth's own (503 for
// a start failure, as the OpenAI path uses); 529 is Anthropic's overloaded
// code, and clients accept 503 with Retry-After already.
func anthropicError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
		w.Header().Set("Retry-After", "30")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody(status, code, msg, true))
}

// errorBody is the error object in the shape the route's client reads.
func errorBody(status int, code, msg string, anthropic bool) map[string]any {
	if !anthropic {
		return berthError(code, msg)
	}
	return map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    anthropicErrorType(status, code),
			"message": anthropicMessage(code, msg),
		},
	}
}

// apiErrorFor writes the error in the shape the route's client reads: the
// Anthropic body on an Anthropic route, the OpenAI body everywhere else.
func apiErrorFor(w http.ResponseWriter, status int, code, msg string, anthropic bool) {
	if anthropic {
		anthropicError(w, status, code, msg)
		return
	}
	apiErrorCode(w, status, code, msg)
}

// apiErrorCode is an OpenAI-shaped error with a reason code a client can
// branch on; a 503 also says when to try again (30 s unless the caller
// already set a time it knows).
func apiErrorCode(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
		w.Header().Set("Retry-After", "30")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(berthError(code, msg))
}

// berthError is the OpenAI-shaped error body, with the reason code when
// there is one. The JSON path encodes it; the streaming path sends it as
// one SSE event.
func berthError(code, msg string) map[string]any {
	e := map[string]any{"message": msg, "type": "berth"}
	if code != "" {
		e["code"] = code
	}
	return map[string]any{"error": e}
}

// startError is why an engine could not be brought up for a request.
type startError struct {
	queueTimeout bool   // the broker's own wait expired
	code         string // no_start, outranked, drained_while_starting, no_berth, start_failed, engine_oom, not_ready, no_headroom
	msg          string
	retry        time.Duration // when set, the client is told to try again after this (Retry-After)
	// queue is the engine's lease's place in line when the start timed out
	// waiting for the card, 0 when it was not waiting; estimate is the
	// broker's lower-bound start estimate for it, 0 for unknown.
	queue    int
	estimate time.Duration
}

func (e *startError) Error() string { return e.msg }

// classify reads why a start ended before its engine answered: the lease
// outcomes from what the in-process berth run printed (stderr), a crash from
// the engine's own output, where the cause is.
func classify(name string, exit int, stderr, output string) *startError {
	last := lastLine(stderr)
	switch {
	case strings.Contains(stderr, "juggle:"):
		return &startError{code: "outranked", msg: fmt.Sprintf("%s lost a juggle for the card: %s", name, last)}
	case strings.Contains(stderr, "berth: draining"):
		return &startError{code: "drained_while_starting", msg: fmt.Sprintf("%s was drained before it answered: %s", name, last)}
	case exit == runner.ExitRefused:
		return &startError{code: "no_berth", msg: fmt.Sprintf("%s got no berth: %s", name, last), queueTimeout: strings.HasPrefix(last, "berth: refused: gave up after ")}
	}
	cause := causeLine(output)
	if cause == "" {
		cause = last
	}
	if oomLine.MatchString(output) {
		return &startError{code: "engine_oom", msg: fmt.Sprintf("%s ran out of GPU memory while starting (exit %d): %s", name, exit, cause)}
	}
	return &startError{code: "start_failed", msg: fmt.Sprintf("%s did not start (exit %d): %s", name, exit, cause)}
}

// errLine marks a line of engine output that reads as a failure; oomLine one
// that names a GPU allocation failure, in the words the common engines use
// (CUDA and PyTorch, cuBLAS handle creation, llama.cpp, Vulkan, ROCm).
var (
	errLine = regexp.MustCompile(`(?i)error|fail|fatal|panic|exception|traceback|abort|denied|cannot|unable|no such|not found|out of memory|status [1-9]`)
	oomLine = regexp.MustCompile(`(?i)out of memory|CUDA_ERROR_OUT_OF_MEMORY|cudaErrorMemoryAllocation|OutOfMemoryError|CUBLAS_STATUS_ALLOC_FAILED|cublasCreate\S*:? cuBLAS status [13]\b|failed to allocate .*buffer|ErrorOutOfDeviceMemory|hipErrorOutOfMemory`)
)

// causeLine is the last line of the engine's output that reads as a
// failure, else its last line; empty when it printed nothing. Long lines
// are cut so an error body stays readable.
func causeLine(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	pick := ""
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		if pick == "" {
			pick = l
		}
		if errLine.MatchString(l) {
			pick = l
			break
		}
	}
	if len(pick) > 300 {
		pick = pick[:300] + "..."
	}
	return pick
}

// maxRequestBody is the largest model request body the gateway reads: 256 MiB
// of prompt text and images. A body past it is refused with 413 rather than
// cut, which used to parse as a JSON failure and answer "the request needs a
// model".
const maxRequestBody = 256 << 20

// readLimitedBody reads r.Body up to limit bytes. It answers 413 itself when
// the body is larger, from the Content-Length before reading anything or from
// the bytes read when a stream omits its length. The message names the limit.
func readLimitedBody(w http.ResponseWriter, r *http.Request, limit int64, anthropic bool) ([]byte, bool) {
	tooLarge := func() {
		apiErrorFor(w, http.StatusRequestEntityTooLarge, "body_too_large",
			fmt.Sprintf("the request body is larger than the %s limit", bodyLimitName(limit)), anthropic)
	}
	if r.ContentLength > limit {
		tooLarge()
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		apiErrorFor(w, http.StatusBadRequest, "", "read body: "+err.Error(), anthropic)
		return nil, false
	}
	if int64(len(body)) > limit {
		tooLarge()
		return nil, false
	}
	return body, true
}

// preflight refuses a request whose prompt cannot fit the context window a
// live engine reports, before the engine fails late on it. A prompt no longer
// in bytes than the window cannot need more tokens than it has bytes, so it
// passes at once. Otherwise the engine counts the prompt with its own
// tokenizer, and the request is refused only when that count is over the
// window. A window of 0 means the engine reported none and the request
// passes. It answers the request itself and returns false when it refuses.
func (g *Gateway) preflight(ctx context.Context, w http.ResponseWriter, t target, model string, body []byte, engines []proto.Engine, anthropic bool) bool {
	if !t.live {
		return true
	}
	window, name := liveWindow(t.url, model, engines)
	if window <= 0 {
		return true
	}
	texts := promptTexts(body)
	var nbytes int64
	for _, s := range texts {
		nbytes += int64(len(s))
	}
	// A token holds at least one byte, so this many bytes cannot need more
	// tokens than the window.
	if nbytes <= int64(window) {
		return true
	}
	tokens, ok := g.countTokens(ctx, t, model, strings.Join(texts, "\n"))
	if !ok || tokens <= window {
		return true
	}
	msg := fmt.Sprintf("the prompt is %d tokens, and %s has a context window of %d tokens", tokens, name, window)
	if alt := g.contextAlternative(ctx, t, model, window, engines); alt != "" {
		msg += "; " + alt
	}
	apiErrorFor(w, http.StatusBadRequest, "context_exceeded", msg, anthropic)
	return false
}

// countTokens asks the live engine to tokenize text and returns the token
// count. The chat template adds tokens on top, so the count is a lower bound
// on what the request needs. Any failure returns ok false and the request
// passes: a broken tokenizer endpoint must not stop traffic. llama-swap
// reaches its model through /upstream/<model>; other engines answer
// /tokenize. It sends the engine's own key when the engine has one.
func (g *Gateway) countTokens(ctx context.Context, t target, model, text string) (int, bool) {
	entry := g.engineEntry(t)
	path := "/tokenize"
	if entry != nil && entry.Type == "llama-swap" {
		path = "/upstream/" + url.PathEscape(model) + "/tokenize"
	}
	payload, err := json.Marshal(map[string]string{"content": text})
	if err != nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(t.url, "/")+path, bytes.NewReader(payload))
	if err != nil {
		return 0, false
	}
	req.Header.Set("Content-Type", "application/json")
	g.engineAuth(entry, req)
	resp, err := g.client().Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	var out struct {
		Tokens []int `json:"tokens"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out) != nil || out.Tokens == nil {
		return 0, false
	}
	return len(out.Tokens), true
}

// liveWindow is the context window the engine behind url reports for model:
// the model's own window when it lists one, else the engine's. 0 means the
// engine reports none.
func liveWindow(url, model string, engines []proto.Engine) (int, string) {
	want := strings.TrimRight(url, "/")
	for _, e := range engines {
		if strings.TrimRight(e.URL, "/") != want {
			continue
		}
		window := e.Window
		// llama-swap reports the largest window of its ready children.
		// Another model can have a different window or still be loading.
		if e.Type == "llama-swap" && len(e.Models) > 0 {
			window = 0
		}
		for _, m := range e.Models {
			if m.Name == model && m.Window > 0 {
				window = m.Window
			}
		}
		return window, e.Name
	}
	return 0, ""
}

// contextAlternative names another way to run model when one has more room: a
// live engine that lists the model with a larger window, else a configured
// engine that serves it. It is empty when there is none. The listing call can
// reach another engine, so it only runs on the refusal path.
func (g *Gateway) contextAlternative(ctx context.Context, t target, model string, window int, engines []proto.Engine) string {
	want := strings.TrimRight(t.url, "/")
	for _, e := range engines {
		if !e.Up || strings.TrimRight(e.URL, "/") == want {
			continue
		}
		alt, _ := liveWindow(e.URL, model, engines)
		if alt > window && slices.Contains(g.listed(ctx, e.URL), model) {
			return fmt.Sprintf("%s lists %q with a %d-token window", e.Name, model, alt)
		}
	}
	for i := range g.Engines {
		e := &g.Engines[i]
		if strings.TrimRight(e.URL, "/") != want && slices.Contains(e.Serves, model) {
			return fmt.Sprintf("the configured engine %s serves %q", e.Name, model)
		}
	}
	return ""
}

// promptTexts is every prompt text in a request body, in order: each
// message's content (a string or text parts) and the top-level prompt (a
// string, text parts, or a list of strings). Images and other parts
// contribute nothing.
func promptTexts(body []byte) []string {
	var req struct {
		Prompt   json.RawMessage `json:"prompt"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	var out []string
	for _, m := range req.Messages {
		out = appendTexts(out, m.Content)
	}
	return appendTexts(out, req.Prompt)
}

// appendTexts adds the text in one content or prompt value to out: a string,
// a list of text parts, or a list of strings. Anything else adds nothing.
func appendTexts(out []string, raw json.RawMessage) []string {
	if len(raw) == 0 {
		return out
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return append(out, s)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		for _, p := range parts {
			if p.Type == "text" || p.Type == "" {
				out = append(out, p.Text)
			}
		}
		return out
	}
	var strs []string
	if json.Unmarshal(raw, &strs) == nil {
		return append(out, strs...)
	}
	return out
}

// bodyLimitName is a body limit for an error message: whole MiB when the
// limit is whole MiB, else whole KiB. It reads the limit itself, so a changed
// constant cannot leave the message behind.
func bodyLimitName(limit int64) string {
	if limit >= 1<<20 && limit%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", limit>>20)
	}
	return fmt.Sprintf("%d KiB", limit>>10)
}

// forward reads the model from the body, makes sure its engine is up (under
// a lease), then proxies the request unchanged. A streaming request whose
// engine is down gets the SSE preamble first, so the wait for the cold
// start carries keep-alive comments and holds clients with idle timeouts.
func (g *Gateway) forward(w http.ResponseWriter, r *http.Request) {
	anthropic := anthropicPath(r.URL.Path)
	body, ok := readLimitedBody(w, r, maxRequestBody, anthropic)
	if !ok {
		return
	}
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		apiErrorFor(w, http.StatusBadRequest, "", "the request body is not valid JSON: "+err.Error(), anthropic)
		return
	}
	if req.Model == "" {
		apiErrorFor(w, http.StatusBadRequest, "", "the request needs a model", anthropic)
		return
	}
	t, ok := g.resolve(r.Context(), req.Model, r.PathValue("card"))
	if !ok && r.PathValue("card") == "" {
		if p, ok := g.peerFor(r.Context(), req.Model); ok {
			g.toPeer(w, r, p, body)
			return
		}
	}
	if !ok {
		notServed(w, req.Model, r.PathValue("card"), anthropic)
		return
	}
	// Resolve first: the same client name may map to different models on different cards.
	entry := g.engineEntry(t)
	if entry != nil && entry.Aliases[req.Model] != "" {
		req.Model = entry.Aliases[req.Model]
		body = rewriteModel(body, req.Model)
	}
	if !g.preflight(r.Context(), w, t, req.Model, body, g.live(), anthropic) {
		return
	}
	preamble := false
	var fb *config.Engine
	var waited time.Duration
	if !t.live {
		if req.Stream {
			preamble = true
			ssePreamble(w)
			var err error
			fb, waited, err = g.waitPrimary(r.Context(), t.engine, w)
			if err != nil {
				g.sseFailure(r.Context(), w, t.engine.Name, req.Model, err, anthropic)
				return
			}
		} else {
			var err error
			fb, waited, err = g.waitPrimary(r.Context(), t.engine, nil)
			if err != nil {
				g.startFailed(r.Context(), w, t.engine.Name, req.Model, err, anthropic)
				return
			}
		}
	}
	base := t.url
	// The request ends at the fallback when it switched to it, else the
	// engine that serves the model. Either way it carries that engine's
	// own key when it has one: the client's node key is a credential for
	// this gateway and goes no further, a fallback included.
	if fb != nil {
		base, body = g.tookFallback(r.Context(), w, preamble, t.engine, fb, waited, body)
		entry = fb
	}
	g.engineAuth(entry, r)
	u, err := url.Parse(base)
	if err != nil {
		apiError(w, http.StatusInternalServerError, "engine url: "+err.Error())
		return
	}
	p := g.proxyTo(u, w, r)
	g.watchLateAnswer(p, entry)
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Host = u.Host
	if preamble {
		// The preamble promised plain SSE. Without the client's own
		// Accept-Encoding, the transport undoes any compression.
		r.Header.Del("Accept-Encoding")
		b := &bodyOnly{ResponseWriter: w} // the SSE preamble owns the headers
		p.ServeHTTP(b, r)
		b.finish(anthropic)
		return
	}
	p.ServeHTTP(w, r)
}

// watchLateAnswer remembers a launch that finished after the original
// request left. Only the engine that served the retry gets credit. A
// later request cannot tell us when loading ended, so it adds no sample.
func (g *Gateway) watchLateAnswer(p *httputil.ReverseProxy, e *config.Engine) {
	if e == nil {
		return
	}
	g.mu.Lock()
	s := g.running[e.Name]
	pending := s != nil && !s.answered && !s.withdrawn && !s.grantAt.IsZero()
	g.mu.Unlock()
	if !pending {
		return
	}
	modify := p.ModifyResponse
	p.ModifyResponse = func(resp *http.Response) error {
		if err := modify(resp); err != nil {
			return err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			g.mu.Lock()
			if g.running[e.Name] == s && !s.withdrawn {
				s.answered = true
				delete(g.failed, e.Name)
			}
			g.mu.Unlock()
		}
		return nil
	}
}

// keepAliveEvery is how often a streaming request that waits for its
// engine gets an SSE comment. A var so tests need not wait 10 s.
var keepAliveEvery = 10 * time.Second

// ssePreamble sends a streaming response's headers before the engine is
// up, so the keep-alive comments can start while it loads.
func ssePreamble(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(w).Flush()
}

// sseFailure answers a streaming request whose engine would not come up. An
// Anthropic route gets an error event in the Anthropic streaming shape, with
// no DONE after it. Every other route gets the OpenAI-shaped error as one SSE
// event, then DONE as its own event. A client joins the data lines of one
// event, so the two on one event read as JSON followed by "[DONE]", which does
// not parse.
func (g *Gateway) sseFailure(ctx context.Context, w http.ResponseWriter, engine, what string, err error, anthropic bool) {
	code := ""
	var se *startError
	if errors.As(err, &se) {
		code = se.code
	}
	g.logFor(ctx).Warn("gateway start failed", "engine", engine, "request", what, "code", code, "err", err)
	b, _ := json.Marshal(errorBody(http.StatusServiceUnavailable, code, err.Error(), anthropic))
	sseError(w, b, anthropic)
}

// sseError ends a stream with body, an error object on one line.
func sseError(w http.ResponseWriter, body []byte, anthropic bool) {
	if anthropic {
		fmt.Fprintf(w, "event: error\ndata: %s\n\n", body)
	} else {
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", body)
	}
	_ = http.NewResponseController(w).Flush()
}

// bodyOnly is a ResponseWriter whose headers are already on the wire: the
// SSE preamble went out while the engine loaded. The engine's body streams
// through and header changes are dropped. The client can no longer see an
// error status, so the body of one is held back for finish.
type bodyOnly struct {
	http.ResponseWriter
	status int // the error status, 0 while there is none
	held   []byte
}

// maxHeldError bounds the error body bodyOnly keeps.
const maxHeldError = 64 << 10

func (b *bodyOnly) WriteHeader(status int) {
	if status >= http.StatusBadRequest {
		b.status = status
	}
}

func (b *bodyOnly) Write(p []byte) (int, error) {
	if b.status == 0 {
		return b.ResponseWriter.Write(p)
	}
	b.held = append(b.held, p[:min(len(p), maxHeldError-len(b.held))]...)
	return len(p), nil
}

func (b *bodyOnly) Flush() {
	if b.status == 0 {
		_ = http.NewResponseController(b.ResponseWriter).Flush()
	}
}

// finish sends a held error as the stream's last event. An error object in
// the route's shape goes out as the engine wrote it; anything else is quoted
// in one of the gateway's.
func (b *bodyOnly) finish(anthropic bool) {
	if b.status == 0 {
		return
	}
	var e struct {
		Type  string         `json:"type"`
		Error map[string]any `json:"error"`
	}
	var line bytes.Buffer
	if json.Unmarshal(b.held, &e) == nil && e.Error != nil && (!anthropic || e.Type == "error") &&
		json.Compact(&line, b.held) == nil {
		sseError(b.ResponseWriter, line.Bytes(), anthropic)
		return
	}
	msg := fmt.Sprintf("the engine answered %d", b.status)
	if text := strings.TrimSpace(string(b.held)); text != "" {
		msg += ": " + text
	}
	body, _ := json.Marshal(errorBody(b.status, "engine_error", msg, anthropic))
	sseError(b.ResponseWriter, body, anthropic)
}

// wait blocks until the engine for the model named in the query answers,
// for harnesses that pre-warm before their first real request. A failed
// start is the same 503 the request path answers with.
func (g *Gateway) wait(w http.ResponseWriter, r *http.Request) {
	model := r.URL.Query().Get("model")
	if model == "" {
		apiError(w, http.StatusBadRequest, "name the model to wait for: /v1/berth/wait?model=NAME")
		return
	}
	t, ok := g.resolve(r.Context(), model, r.PathValue("card"))
	if !ok {
		notServed(w, model, r.PathValue("card"), false)
		return
	}
	if !t.live {
		if err := g.ensure(r.Context(), t.engine, false); err != nil {
			g.startFailed(r.Context(), w, t.engine.Name, model, err, false)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"model": model, "ready": true})
}

// startFailed answers a request whose engine would not come up: a 503
// carrying the reason code a client can branch on, in the route's error shape.
func (g *Gateway) startFailed(ctx context.Context, w http.ResponseWriter, engine, what string, err error, anthropic bool) {
	code := ""
	var se *startError
	if errors.As(err, &se) {
		code = se.code
	}
	g.logFor(ctx).Warn("gateway start failed", "engine", engine, "request", what, "code", code, "err", err)
	if se != nil && se.retry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((se.retry+time.Second-1)/time.Second)))
	}
	if se != nil && se.queue > 0 {
		w.Header().Set("X-Berth-Queue-Position", strconv.Itoa(se.queue))
		if se.estimate > 0 {
			w.Header().Set("X-Berth-Start-Estimate", fmt.Sprintf("%d; lower-bound", int((se.estimate+time.Second-1)/time.Second)))
		}
	}
	apiErrorFor(w, http.StatusServiceUnavailable, code, err.Error(), anthropic)
}

// comfyTarget finds a live ComfyUI first, else a configured one the
// gateway may start. While a lease is leaving, the UI can still read
// the queue but a new prompt must wait for the lease to settle.
func (g *Gateway) comfyTarget(ctx context.Context, prompt bool) (target, bool) {
	if st := g.nodeStatus(); st != nil {
		for _, e := range st.Engines {
			if !e.Up || e.Type != "comfyui" || fit.Parked(st, e.Name) || !g.comfyAnswers(ctx, e.URL) {
				continue
			}
			if prompt && fit.Leaving(st, e.Name) {
				// Keep the same engine as the UI while ensure waits.
				if entry := g.engineByName(e.Name); entry != nil {
					return target{url: e.URL, engine: entry}, true
				}
				continue
			}
			return target{url: e.URL, live: true}, true
		}
	}
	for i := range g.Engines {
		e := &g.Engines[i]
		if e.Type == "comfyui" {
			return target{url: e.URL, engine: e}, true
		}
	}
	return target{}, false
}

// comfyAnswers is true when ComfyUI's queue endpoint responds. The
// /v1/models probe the chat path uses does not exist on ComfyUI.
func (g *Gateway) comfyAnswers(ctx context.Context, base string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/queue", nil)
	if err != nil {
		return false
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// ComfyUIHandler is ComfyUI's own port behind Berth: the web UI, its API
// and websocket pass through unchanged, and a queued workflow (/prompt, or
// /api/prompt from the web UI) first wakes or starts ComfyUI under its
// lease as a person's switch, so a client here never meets a parked
// ComfyUI with no card. It takes no key: it serves what ComfyUI's own
// port served.
func (g *Gateway) ComfyUIHandler() http.Handler {
	g.adoptOnce.Do(g.adopt)
	prompt := func(w http.ResponseWriter, r *http.Request) { g.comfyPrompt(w, r, true) }
	mux := http.NewServeMux()
	mux.HandleFunc("POST /prompt", prompt)
	mux.HandleFunc("POST /api/prompt", prompt)
	// A queued /api/prompt keeps its Berth id even after submission.
	// Pass native history requests through on their original route.
	mux.HandleFunc("GET /api/history/{id}", func(w http.ResponseWriter, r *http.Request) {
		if id := r.PathValue("id"); strings.HasPrefix(id, deferredPrefix) && !strings.Contains(id, "/") {
			g.deferredHistory(w, r, id)
			return
		}
		g.comfyProxy(w, r)
	})
	mux.HandleFunc("/", g.comfyProxy)
	return withRequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), keepHost{}, true)))
	}))
}

// keepHost marks a request on ComfyUI's port: it reaches ComfyUI with the
// Host the browser sent, because ComfyUI refuses a request whose Origin
// does not match its Host.
type keepHost struct{}

// comfyPrompt queues a workflow: it makes sure ComfyUI is up under a lease
// (draining the holder like any other request, holding this request until
// the engine answers), then proxies the prompt unchanged. switched marks a
// person's switch, as ensure takes it.
func (g *Gateway) comfyPrompt(w http.ResponseWriter, r *http.Request, switched bool) {
	t, ok := g.comfyTarget(r.Context(), true)
	if !ok {
		apiError(w, http.StatusNotFound, "no ComfyUI engine on this node (configure an engine of type comfyui)")
		return
	}
	if e := g.engineEntry(t); queuesComfy(e) {
		if why := fit.OutOfReach(node.View(g.nodeStatus(), e.GPU)); why != "" {
			g.deferPrompt(w, r, e, why)
			return
		}
	}
	if !t.live {
		// net/http notices that a client left only once the body is read,
		// so read it before the wait: a workflow whose client is gone must
		// not run when ComfyUI comes up.
		body, ok := readLimitedBody(w, r, maxRequestBody, false)
		if !ok {
			return
		}
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		if err := g.ensure(r.Context(), t.engine, switched); err != nil {
			g.startFailed(r.Context(), w, t.engine.Name, "prompt", err, false)
			return
		}
	}
	g.comfyProxyTo(t, w, r, true)
}

// comfyProxy passes the rest of the ComfyUI surface (/ws, /history, /view,
// /upload, /queue) to the engine unchanged, streaming. /prompt is the entry
// point that starts a down engine; these answer 503 naming it instead, so
// a thumbnail fetch never cold-starts a 12 GB server by accident.
func (g *Gateway) comfyProxy(w http.ResponseWriter, r *http.Request) {
	if id, ok := strings.CutPrefix(r.URL.Path, "/history/"); ok && strings.HasPrefix(id, deferredPrefix) {
		g.deferredHistory(w, r, id)
		return
	}
	t, ok := g.comfyTarget(r.Context(), false)
	if !ok {
		apiError(w, http.StatusNotFound, "no ComfyUI engine on this node (configure an engine of type comfyui)")
		return
	}
	if !t.live && !g.comfyAnswers(r.Context(), t.url) {
		apiError(w, http.StatusServiceUnavailable, "ComfyUI is not running; POST /prompt first to start it")
		return
	}
	g.comfyProxyTo(t, w, r, false)
}

func (g *Gateway) comfyProxyTo(t target, w http.ResponseWriter, r *http.Request, prompt bool) {
	u, err := url.Parse(t.url)
	if err != nil {
		apiError(w, http.StatusInternalServerError, "engine url: "+err.Error())
		return
	}
	entry := g.engineEntry(t)
	g.engineAuth(entry, r)
	if r.Context().Value(keepHost{}) == nil {
		r.Host = u.Host
	}
	p := g.proxyTo(u, w, r)
	if prompt {
		g.watchLateAnswer(p, entry)
	}
	p.ServeHTTP(w, r)
}

// ensure starts e under a lease unless this gateway already has, then waits
// until it answers. A start the broker refuses comes back as the reason.
// switched marks a person's switch, which wins a juggle.
// leavingEvery is how often a request held for a draining engine reads the
// lease again.
var leavingEvery = 250 * time.Millisecond

func (g *Gateway) ensure(ctx context.Context, e *config.Engine, switched bool) error {
	// ComfyUI answers no /v1/models; its queue endpoint is the liveness
	// probe instead, so a cold start waits for the real server.
	probe := g.answers
	if e.Type == "comfyui" {
		probe = g.comfyAnswers
	}
	// A draining engine answers until it stops: the request waits for the
	// lease to settle, active again or gone and started anew.
	for fit.Leaving(g.nodeStatus(), e.Name) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(leavingEvery):
		}
	}
	// A parked engine answers while the weights sit in RAM: the resume
	// goes before any probe, or the request is proxied to RAM.
	if parks(e) {
		switch err := g.resume(ctx, e, switched); {
		case err == nil:
			return nil
		case !errors.Is(err, errNotParked):
			return err
		}
	}
	if probe(ctx, e.URL) {
		return nil // already up (started by hand or by its own manager)
	}
	ready := g.ready()
	g.mu.Lock()
	// A cancelled probe also returns false. Check before this request
	// starts an engine or joins another request's start.
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return err
	}
	if g.running == nil {
		g.running = map[string]*started{}
	}
	s, ok := g.running[e.Name]
	starting := false
	if !ok {
		if len(e.Start) == 0 {
			g.mu.Unlock()
			return &startError{code: "no_start", msg: fmt.Sprintf("%s is not answering at %s and has no start command in berth.toml", e.Name, e.URL)}
		}
		if err := g.checkHeadroom(e); err != nil {
			g.mu.Unlock()
			g.logFor(ctx).Warn("gateway start refused", "engine", e.Name, "err", err)
			return err
		}
		if f := g.failed[e.Name]; f != nil {
			if left := time.Until(f.until); left > 0 {
				g.mu.Unlock()
				return &startError{code: f.err.code, retry: left,
					msg: fmt.Sprintf("%s; %d start(s) in a row failed, the next is allowed in %s",
						f.err.msg, f.n, left.Round(time.Second))}
			}
		}
		s = &started{exited: make(chan struct{}), stderr: &lockedBuf{}, output: &tailBuf{}}
		g.running[e.Name] = s
		starting = true
	}
	s.waiters++
	g.mu.Unlock()
	defer g.leave(ctx, e, s)
	retrySwitch := false
	if starting {
		// This gateway runs the start, so its switch gets measured. The
		// engine's position is read now, before its reads begin: the
		// prefetch below warms the page cache as soon as it can, and a
		// share taken after that would call an engine the start warmed
		// one that started warm.
		pos := g.readPosition(e)
		g.mu.Lock()
		s.pos = pos
		g.mu.Unlock()
		if len(e.Prefetch) > 0 {
			// The run takes the lease and the drain starts; the disk is
			// free while that happens, so the reads go first.
			go g.prefetch(e, g.logFor(ctx))
		}
		if e.KVSnapshots != "" {
			// The same wait warms the engine's saved prompt caches, so the
			// restore below reads the page cache where it can.
			go g.kvWarm(e, ready, g.logFor(ctx))
		}
	}

	// The runner gets its own wait when it reaches the broker. Do not
	// wait an extra poll interval or let a slow probe run past --ready.
	wait, cancel := context.WithTimeout(ctx, ready)
	defer cancel()
	if starting {
		go g.run(e, s, ready, switched, g.logFor(ctx))
	} else if switched {
		// A request started the run. It may have lost a juggle or
		// it may still be on its way to the queue.
		retrySwitch = g.switchQueued(e)
	}

	const poll = 250 * time.Millisecond
	// The broker's own timer may expire just before the final read. Sample
	// once during the last interval of a start this request has launched.
	var previous *startError
	var sample <-chan time.Time
	if starting {
		sample = time.After(ready - min(poll, ready/2))
	}
	report := func() *startError {
		return g.queued(e, &startError{code: "not_ready", msg: fmt.Sprintf("%s did not answer within %s", e.Name, ready)})
	}
	next := time.After(0)
	for {
		select {
		case <-next:
			if retrySwitch && wait.Err() == nil {
				retrySwitch = g.switchWhenQueued(e, s)
			}
			if probe(wait, e.URL) && wait.Err() == nil {
				g.markAnswered(e, s)
				if starting && e.KVSnapshots != "" {
					// Only the start this gateway ran restores: its slots are
					// empty, and the restore lands before the first request.
					g.kvRestore(e, g.logFor(ctx))
				}
				return nil
			}
			next = time.After(poll)
		case <-sample:
			previous = report()
		case <-s.exited:
			if s.why == nil {
				// Another request got an answer before this engine stopped.
				return &startError{code: "not_ready", msg: fmt.Sprintf("%s stopped while this request was waiting for it", e.Name)}
			}
			if s.why.code == codeWithdrawn && ctx.Err() == nil {
				return g.ensure(ctx, e, switched) // joined a start its last client had just left
			}
			if wait.Err() == context.DeadlineExceeded && ctx.Err() == nil {
				return s.deadlineError(s.why, previous)
			}
			return s.why
		case <-wait.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			timeout := report()
			if starting {
				g.finishQueuedStart(ctx, e, s)
			}
			return s.deadlineError(timeout, previous)
		}
	}
}

// Prefer the position read at the deadline. Only an explicit queue timeout
// can use the earlier report when the broker has already removed the lease.
func (s *started) deadlineError(current, previous *startError) *startError {
	if previous == nil || previous.queue == 0 || current == nil || current.queue != 0 {
		return current
	}
	select {
	case <-s.exited:
		if s.why != nil && s.why.queueTimeout {
			return previous
		}
	default:
	}
	return current
}

// The runner's queue timer starts when it reaches the broker. A short
// request can end even before the run gets in line. Give this request's
// own run time to finish waiting before returning a 503. A shared start
// or an engine that already holds the card can continue loading.
func (g *Gateway) finishQueuedStart(ctx context.Context, e *config.Engine, s *started) {
	limit, cancel := context.WithTimeout(ctx, leaveLook)
	defer cancel()
	for limit.Err() == nil {
		g.mu.Lock()
		busy := s.waiters > 1 || s.answered || !s.grantAt.IsZero()
		g.mu.Unlock()
		if busy {
			return
		}
		if v := node.View(g.nodeStatus(), e.GPU); v != nil && slices.ContainsFunc(v.Leases, func(l proto.Lease) bool { return l.Engine == e.Name }) {
			return
		}
		select {
		case <-s.exited:
			return
		case <-limit.Done():
			return
		case <-time.After(leavingEvery):
		}
	}
}

// switchWhenQueued follows a switch that found no waiter. Only send it
// again once the same start is in line. Return true to check again on
// the next readiness probe.
func (g *Gateway) switchWhenQueued(e *config.Engine, s *started) bool {
	st := node.View(g.nodeStatus(), e.GPU)
	g.mu.Lock()
	pending := g.running[e.Name] == s && !s.withdrawn && !s.answered && s.grantAt.IsZero()
	g.mu.Unlock()
	if !pending || st == nil {
		return pending
	}
	match := func(l proto.Lease) bool { return l.Engine == e.Name }
	if slices.ContainsFunc(st.Waiting, match) {
		g.switchQueued(e)
		return false
	}
	return !slices.ContainsFunc(st.Leases, match)
}

// codeWithdrawn marks a start that ended because its last client left.
const codeWithdrawn = "withdrawn"

// leaveLook bounds the time to check a new run's place in line.
// It can take a moment for the runner to reach the broker.
const leaveLook = 3 * time.Second

// leave takes one request off a start. When its client left, no other
// request waits on the start and berthd shows it in line for the card, the
// run is stopped, so it does not drain the holder later for nobody. A start
// that got the card goes on, and so does one a previous gateway began.
func (g *Gateway) leave(ctx context.Context, e *config.Engine, s *started) {
	g.mu.Lock()
	s.waiters--
	g.mu.Unlock()
	// Only a client's request ends a start: the gateway's own work has no
	// request ID, and its context ends when the gateway stops.
	if requestID(ctx) == "" || !errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	for end := time.Now().Add(leaveLook); time.Now().Before(end); time.Sleep(leavingEvery) {
		st := g.nodeStatus()
		inLine := st != nil && slices.ContainsFunc(st.Waiting, func(l proto.Lease) bool { return l.Engine == e.Name })
		g.mu.Lock()
		if s.waiters > 0 || s.withdrawn || s.answered || s.pos == nil || !s.grantAt.IsZero() || g.running[e.Name] != s {
			g.mu.Unlock()
			return
		}
		if inLine && s.proc != nil {
			s.withdrawn = true
			g.logFor(ctx).Info("gateway withdraws a queued start; its last client left", "engine", e.Name)
			_ = stopRun(s.proc)
			g.mu.Unlock()
			return
		}
		g.mu.Unlock()
	}
}

// queued adds where the engine's lease waits to a start that timed out: its
// place in line and the broker's start estimate. The estimate counts only the
// measured starts ahead of it, never the holder's time left, so it is a lower
// bound, and the client is told to retry no sooner than it or 30 s.
func (g *Gateway) queued(e *config.Engine, se *startError) *startError {
	v := node.View(g.nodeStatus(), e.GPU)
	if v == nil {
		return se
	}
	for _, l := range v.Waiting {
		if l.Engine == e.Name && l.Position > 0 && (se.queue == 0 || l.Position < se.queue) {
			se.queue, se.estimate = l.Position, time.Duration(l.EstimateS*float64(time.Second))
		}
	}
	if se.queue > 0 {
		se.retry = max(30*time.Second, se.estimate)
		se.msg += fmt.Sprintf("; its lease is number %d in line for the card", se.queue)
	}
	return se
}

func (g *Gateway) ready() time.Duration {
	if g.Ready > 0 {
		return g.Ready
	}
	return 10 * time.Minute
}

// checkHeadroom refuses a cold start that would leave the machine without
// its RAM floor. It never caps, throttles or nices an engine: it only
// refuses to start one. Unknown footprints (no estimate) and boxes that do
// not report memory fail open toward starting.
func (g *Gateway) checkHeadroom(e *config.Engine) error {
	estimate := e.NeedsRAMMiB << 20
	if estimate == 0 {
		return nil
	}
	avail, ok := g.memAvailable()
	if !ok {
		return nil
	}
	d := decideGuard(avail, g.headroomFloor(), estimate)
	if !d.allow {
		return &startError{code: d.code, msg: d.msg}
	}
	return nil
}

func (g *Gateway) headroomFloor() uint64 {
	if g.HeadroomFloor > 0 {
		return g.HeadroomFloor
	}
	return DefaultHeadroomFloor
}

func (g *Gateway) memAvailable() (uint64, bool) {
	if g.MemAvailable != nil {
		return g.MemAvailable()
	}
	s := new(host.Reader).Read()
	if !s.Supported {
		return 0, false
	}
	return s.RAMTotal - s.RAMUsed, true
}

// memPressure reads PSI memory "full avg10". ok is false where the box
// has no PSI, as on Windows and older kernels.
func (g *Gateway) memPressure() (float64, bool) {
	if g.MemPressure != nil {
		return g.MemPressure()
	}
	return host.MemFullPressure("")
}

// run starts e as its own `berth run` process: under the user manager's
// scope (or a new session), so a gateway restart or crash leaves the
// engine up. The process takes the lease and runs the drain ladder
// exactly as any other berth run; the gateway reads its output for the
// tail a failed start quotes, and records it, so the next gateway
// adopts the engine instead of starting it again. The start waits for
// the berth no longer than the request that asked for it, so a start
// the client gave up on cannot fire hours later and take the card.
func (g *Gateway) run(e *config.Engine, s *started, wait time.Duration, switched bool, log *slog.Logger) {
	o := runner.OptionsFor(e, runner.Over{Socket: g.Socket, Group: e.Name, Wait: wait, Switched: switched})
	code, err := g.spawnRun(e.Name, s, o, log)
	if err != nil {
		log.Error("gateway could not start the engine process", "engine", e.Name, "err", err)
		s.why = &startError{code: "start_failed", msg: fmt.Sprintf("%s could not be started: %v", e.Name, err)}
	} else {
		s.code = code
		log.Info("gateway engine exited", "engine", e.Name, "code", code)
	}
	g.mu.Lock()
	delete(g.running, e.Name)
	if !s.answered {
		if s.withdrawn {
			s.why = &startError{code: codeWithdrawn, msg: e.Name + " was not started: its last client left"}
		}
		if s.why == nil {
			s.why = classify(e.Name, s.code, s.stderr.String(), s.output.String())
		}
		// Only a crash cools down: a lost juggle, a drain or a refused
		// lease is the broker's answer, and the next try may well win.
		if s.why.code == "start_failed" || s.why.code == "engine_oom" {
			if g.failed == nil {
				g.failed = map[string]*failure{}
			}
			f := g.failed[e.Name]
			if f == nil {
				f = &failure{}
				g.failed[e.Name] = f
			}
			f.n++
			f.err, f.until = s.why, time.Now().Add(cooldown(f.n))
			log.Warn("gateway start cooling down", "engine", e.Name, "failed_in_a_row", f.n,
				"next_start_in", cooldown(f.n), "cause", s.why.msg)
		}
	}
	g.mu.Unlock()
	close(s.exited)
}

// answers is true when the engine's model list responds.
func (g *Gateway) answers(ctx context.Context, base string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/v1/models", nil)
	if err != nil {
		return false
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// tailBuf keeps the last tailMax bytes written to it. An engine can print
// for days (Strata logs every token batch); only the end says why it died.
type tailBuf struct {
	mu sync.Mutex
	b  []byte
}

const tailMax = 16 << 10

func (t *tailBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - tailMax; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

func (t *tailBuf) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// ansiCSI matches a terminal escape sequence such as a color code.
var ansiCSI = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// lastLine is the engine output's last line as a terminal would show it:
// color codes dropped, and a line redrawn with \r (a progress bar) read
// from its last redraw.
func lastLine(s string) string {
	s = strings.TrimSpace(ansiCSI.ReplaceAllString(s, ""))
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.LastIndexByte(s, '\r'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package gateway

// Deferred ComfyUI jobs. A workflow posted while the card is out of reach
// (passed through to a VM, or held by a game, a hold or a pinned app) on an
// engine with on_busy = "queue" is kept on disk and answered at once with a
// berth job id. The background loop submits it once the card is free, so a
// render asked for during a VM session runs when the card comes back, and
// /history/<berth id> reads ComfyUI's entry under that id.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/fit"
	"github.com/T-Crypt/berth/internal/fsx"
	"github.com/T-Crypt/berth/internal/node"
)

const deferredPrefix = "berth-"

// deferredJob is one queued workflow: the request body as the client sent
// it, and ComfyUI's prompt_id once submitted.
type deferredJob struct {
	ID     string          `json:"id"`
	Engine string          `json:"engine"`
	Body   json.RawMessage `json:"body"`
	At     time.Time       `json:"at"`
	Prompt string          `json:"prompt_id,omitempty"`
}

// deferredBook is DeferredFile's content. Submitted jobs stay, so their
// history reads back by the berth id, until the book trims them.
type deferredBook struct {
	Jobs    []deferredJob `json:"jobs"`
	unsaved bool          // a prompt id from ComfyUI has not reached disk yet
}

// keepSubmitted is how many submitted jobs the book remembers for
// /history; older ones drop off.
const keepSubmitted = 200

func queuesComfy(e *config.Engine) bool {
	return e != nil && e.Type == "comfyui" && e.OnBusy == "queue"
}

// book loads DeferredFile once. If the file is unreadable, return nil
// without caching a partial queue so the next call can retry. Called with
// g.mu held.
func (g *Gateway) book() *deferredBook {
	if g.deferred != nil {
		return g.deferred
	}
	book := &deferredBook{}
	if g.DeferredFile != "" {
		b, err := os.ReadFile(g.DeferredFile)
		if err == nil {
			err = json.Unmarshal(b, book)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			g.log().Warn("comfyui queue unreadable", "file", g.DeferredFile, "err", err)
			return nil
		}
	}
	g.deferred = book
	return book
}

// saveBook writes the book. Called with g.mu held.
func (g *Gateway) saveBook() bool {
	if g.DeferredFile == "" {
		return true
	}
	b, err := json.Marshal(g.deferred)
	if err == nil {
		err = fsx.WriteFile(g.DeferredFile, b, 0o600)
	}
	if err != nil {
		g.log().Warn("comfyui queue not saved", "file", g.DeferredFile, "err", err)
		return false
	}
	if g.deferred.unsaved {
		g.deferred.unsaved = false
		g.log().Info("comfyui queue saved after retry", "file", g.DeferredFile)
	}
	return true
}

// flushReceipts retries a failed save even when the last workflow has
// already been submitted. An intervening enqueue also saves the whole book.
func (g *Gateway) flushReceipts() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.deferred == nil || !g.deferred.unsaved || g.saveBook()
}

// deferPrompt keeps the workflow and answers the way ComfyUI does, with
// the berth job id as the prompt_id and the reason in X-Berth-Deferred.
func (g *Gateway) deferPrompt(w http.ResponseWriter, r *http.Request, e *config.Engine, why string) {
	body, ok := readLimitedBody(w, r, maxRequestBody, false)
	if !ok {
		return
	}
	if !json.Valid(body) {
		apiError(w, http.StatusBadRequest, "the workflow is not JSON")
		return
	}
	job := deferredJob{ID: deferredPrefix + rand.Text(), Engine: e.Name, Body: body, At: time.Now()}
	pending := g.addDeferred(job)
	if pending == 0 {
		apiError(w, http.StatusServiceUnavailable, "could not save the workflow to the ComfyUI queue")
		return
	}
	g.logFor(r.Context()).Info("comfyui job queued until the card is free", "id", job.ID, "why", why, "queued", pending)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Berth-Deferred", why)
	_ = json.NewEncoder(w).Encode(map[string]any{"prompt_id": job.ID, "number": pending, "node_errors": map[string]any{}})
}

// addDeferred returns the job's position, or zero if it could not be
// queued. A client can retry a failed request without running it twice.
func (g *Gateway) addDeferred(job deferredJob) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	book := g.book()
	if book == nil {
		return 0
	}
	n := len(book.Jobs)
	book.Jobs = append(book.Jobs, job)
	if !g.saveBook() {
		book.Jobs = slices.Delete(book.Jobs, n, n+1)
		return 0
	}
	pending := 0
	for _, j := range book.Jobs {
		if j.Prompt == "" {
			pending++
		}
	}
	return pending
}

// deferredLease reports whether the card is free apart from the engine
// itself. An empty id on a free card also covers an external ComfyUI.
func (g *Gateway) deferredLease(e *config.Engine) (string, bool) {
	view := node.View(g.nodeStatus(), e.GPU)
	var id string
	if view != nil && len(view.Leases) == 1 {
		l := view.Leases[0]
		if l.ID == "" || l.Engine != e.Name || l.State != "active" || l.Pinned || l.Training {
			return "", false
		}
		id = l.ID
		view.Leases = nil // node.View gives us a private copy
	}
	return id, fit.CardFree(view)
}

type deferredTarget struct {
	engine    *config.Engine
	lease     string
	remaining time.Duration
}

// deferredEngine starts or probes the engine a job was queued for. A
// hold or a handoff can arrive while we wait, so check the card again
// and remember which lease the remaining submissions can use.
func (g *Gateway) deferredEngine(ctx context.Context, name string) *deferredTarget {
	e := g.engineByName(name)
	if !queuesComfy(e) {
		return nil
	}
	before, ok := g.deferredLease(e)
	if !ok {
		return nil
	}
	if before != "" {
		// An engine that can park may answer /queue before its wake ends.
		if parks(e) || !g.comfyAnswers(ctx, e.URL) {
			return nil
		}
	} else if err := g.ensure(ctx, e, false); err != nil {
		g.log().Warn("comfyui did not start for the queued jobs; they stay queued", "engine", e.Name, "err", err)
		return nil
	}
	lease, ok := g.deferredLease(e)
	if !ok || before != "" && lease != before {
		return nil
	}
	return &deferredTarget{engine: e, lease: lease}
}

// submitDeferred hands each available ComfyUI engine its queued jobs in
// order, recording the prompt_id for each. Jobs for unavailable engines
// and jobs ComfyUI refuses stay queued. It reports whether any were pending.
func (g *Gateway) submitDeferred(ctx context.Context) bool {
	if !g.flushReceipts() {
		return false
	}
	g.mu.Lock()
	book := g.book()
	if book == nil {
		g.mu.Unlock()
		return false
	}
	var todo []deferredJob
	for _, j := range book.Jobs {
		if j.Prompt == "" {
			todo = append(todo, j)
		}
	}
	g.mu.Unlock()
	if len(todo) == 0 {
		return false
	}
	// Charge each engine only for its own work in this pass. A slow
	// start on one card must not consume the timeout for another.
	ready := make(map[string]*deferredTarget)
	for _, j := range todo {
		if ctx.Err() != nil {
			break
		}
		target, known := ready[j.Engine]
		left := g.ready()
		if known {
			if target == nil || target.remaining <= 0 {
				continue
			}
			left = target.remaining
		}
		deadline := time.Now().Add(left)
		sctx, cancel := context.WithDeadline(ctx, deadline)
		if !known {
			target = g.deferredEngine(sctx, j.Engine)
		} else if lease, ok := g.deferredLease(target.engine); !ok || lease != target.lease {
			target = nil
		}
		ready[j.Engine] = target
		if target == nil {
			cancel()
			continue
		}
		id, err := g.postPrompt(sctx, target.engine, j.Body)
		cancel()
		target.remaining = time.Until(deadline)
		if err != nil {
			g.log().Warn("queued comfyui job refused; it stays queued", "id", j.ID, "err", err)
			continue
		}
		g.mu.Lock()
		book.submitted(j, id)
		if !g.saveBook() {
			// ComfyUI accepted the workflow. Retry only the save.
			book.unsaved = true
			g.mu.Unlock()
			return true
		}
		g.mu.Unlock()
		g.log().Info("queued comfyui job submitted", "id", j.ID, "prompt_id", id, "waited", time.Since(j.At).Round(time.Second))
	}
	return true
}

// submitted moves a job to the end of the history, even if it took
// several tries. Only submitted jobs count against the limit. Pending
// jobs keep their order for the next attempt.
func (b *deferredBook) submitted(job deferredJob, prompt string) {
	submitted := 1 // including this job
	for _, j := range b.Jobs {
		if j.Prompt != "" {
			submitted++
		}
	}
	b.Jobs = slices.DeleteFunc(b.Jobs, func(j deferredJob) bool {
		if j.ID == job.ID {
			return true
		}
		if j.Prompt != "" && submitted > keepSubmitted {
			submitted--
			return true
		}
		return false
	})
	job.Prompt = prompt
	b.Jobs = append(b.Jobs, job)
}

// postPrompt sends one workflow to ComfyUI and returns its prompt_id.
func (g *Gateway) postPrompt(ctx context.Context, e *config.Engine, body []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(e.URL, "/")+"/prompt", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var got struct {
		PromptID string `json:"prompt_id"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &got) != nil || got.PromptID == "" {
		return "", fmt.Errorf("ComfyUI answered %d: %s", resp.StatusCode, bytes.TrimSpace(b))
	}
	return got.PromptID, nil
}

// deferredHistory answers /history/<berth id>: {} while the job waits, as
// ComfyUI answers for a prompt it has not finished, then ComfyUI's entry
// for the submitted prompt under the berth id.
func (g *Gateway) deferredHistory(w http.ResponseWriter, r *http.Request, id string) {
	g.mu.Lock()
	book := g.book()
	if book == nil {
		g.mu.Unlock()
		apiError(w, http.StatusServiceUnavailable, "could not read the ComfyUI queue")
		return
	}
	var job *deferredJob
	for _, j := range book.Jobs {
		if j.ID == id {
			job = &j
			break
		}
	}
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if job == nil || job.Prompt == "" {
		_, _ = io.WriteString(w, "{}")
		return
	}
	var e *config.Engine
	for i := range g.Engines {
		if g.Engines[i].Name == job.Engine {
			e = &g.Engines[i]
		}
	}
	if e == nil {
		_, _ = io.WriteString(w, "{}")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimRight(e.URL, "/")+"/history/"+job.Prompt, nil)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp, err := g.client().Do(req)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "ComfyUI is not answering: "+err.Error())
		return
	}
	defer resp.Body.Close()
	var entries map[string]json.RawMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&entries); err != nil {
		apiError(w, http.StatusBadGateway, "ComfyUI's history is not JSON")
		return
	}
	out := map[string]json.RawMessage{}
	if v, ok := entries[job.Prompt]; ok {
		out[job.ID] = v
	}
	_ = json.NewEncoder(w).Encode(out)
}

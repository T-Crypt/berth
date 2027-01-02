// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package engines

import (
	"strings"
	"time"

	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/proto"
)

// Busy says whether the engine a lease belongs to is serving right now: a
// request in flight (a llama.cpp slot processing, vLLM/SGLang requests
// running), queued work (ComfyUI's queue), or a model still loading. name is
// a lease's group or engine name: an engine's own name, or a model one of the
// engines lists (llama-swap leases each model under its own name). known is
// false when no fresh reading answers that, and the caller should assume busy.
func (w *Watcher) Busy(name string) (busy, known bool) {
	return w.busy(name, "", "")
}

// BusyOn gives one broker its activity lookup. A model can be loaded
// on several cards at once, with different requests on each copy.
func (w *Watcher) BusyOn(card, addr string) func(string) (bool, bool) {
	return func(name string) (bool, bool) { return w.busy(name, card, addr) }
}

func (w *Watcher) busy(name, card, addr string) (busy, known bool) {
	if w == nil || name == "" {
		return false, false
	}
	every := w.Every
	if every <= 0 {
		every = 5 * time.Second
	}
	stale := 3*every + 5*time.Second
	e := w.activitySource(name, card, addr)
	if !e.Up || time.Since(e.At) > stale {
		return false, false // down, loading, or an old reading: nobody can say it is idle
	}
	if e.Metrics.Processing > 0 || e.Metrics.Waiting > 0 {
		return true, true
	}
	for _, s := range e.Slots {
		if s.Processing {
			return true, true
		}
	}
	for _, m := range e.Models {
		if m.State != "" && m.State != "ready" && m.State != "loaded" {
			return true, true // starting or stopping
		}
	}
	return false, e.Metrics.InFlightReported
}

// Resolve engine and group names before looking at models. Even an engine
// still waiting for its first poll owns its name. A model listed by another
// engine cannot tell us whether this one is idle.
func (w *Watcher) activitySource(name, card, addr string) proto.Engine {
	w.mu.Lock()
	defer w.mu.Unlock()
	all := w.all()
	for _, e := range all {
		if strings.EqualFold(e.Name, name) {
			return w.state[e.Name]
		}
	}
	// Prefer a configured replica on this card. Keep a server with no
	// card information (for example a discovered engine) as a fallback.
	var fallback proto.Engine
	for _, e := range all {
		reading := w.state[e.Name]
		for _, m := range reading.Models {
			if !strings.EqualFold(m.Name, name) {
				continue
			}
			if card == "" {
				return reading
			}
			for key := range strings.SplitSeq(e.GPU, ",") {
				if key == card || addr != "" && gpu.SysfsAddr(key) == addr {
					return reading
				}
			}
			if e.GPU == "" && fallback.Name == "" {
				fallback = reading
			}
			break
		}
	}
	return fallback
}

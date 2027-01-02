// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/T-Crypt/berth/internal/comfy"
	"github.com/T-Crypt/berth/internal/httpauth"
)

// comfySession retains the original grant and work evidence across refused
// attempts. Failure timers belong to each wait, not to the session lifetime.
type comfySession struct {
	granted     time.Time
	baseline    map[string]bool
	observed    bool
	initialized bool
}

func (session *comfySession) wait(o Options, done <-chan struct{}, say func(string, ...any)) bool {
	every := o.pollEvery()
	bound := 4 * o.Grace
	if bound <= 0 {
		bound = 2 * time.Minute
	}
	if !o.ExitComfyUIIdle {
		if o.DrainMax > 0 {
			bound = o.DrainMax
		} else if !o.FailClosed {
			bound = 0
		}
	}
	last := ""
	idleAfter := o.ExitComfyUIIdleAfter
	wait := &boundaryWait{engine: o.Engine, max: o.DrainMax, refuse: o.FailClosed, ceiling: o.ceiling, because: o.preemptFor}
	var queueBad, histBad time.Time
	var idleNow bool
	// Capture history before the first queue read, so work completed during
	// that read belongs to this grant. History is used only by session release.
	if session.granted.IsZero() {
		session.granted = time.Now()
	}
	if !session.initialized {
		session.initialized = true
		if o.ExitComfyUIIdle {
			_, _ = session.checkHistory(o.DrainComfyUI, o.APIKey)
		}
	}
	for {
		if o.yielded != nil && o.yielded() {
			say("ComfyUI yielded the card from inside its job; handing off")
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		running, pending, err := comfy.Queue(httpauth.WithBearer(ctx, o.APIKey), o.DrainComfyUI)
		cancel()
		var now string
		switch {
		case err != nil:
			idleNow = false
			if queueBad.IsZero() {
				queueBad = time.Now()
			}
			now = fmt.Sprintf("cannot read the ComfyUI queue (%v); waiting", err)
			wait.note("queue unreadable", "queue unreadable")
		default:
			queueBad = time.Time{}
			idleNow = running == 0 && pending == 0
			switch {
			case running > 0 || pending > 0:
				session.observed = true
				now = fmt.Sprintf("waiting for ComfyUI to finish: %d running, %d queued", running, pending)
				desc := fmt.Sprintf("%d jobs running, %d queued", running, pending)
				if running == 1 {
					desc = fmt.Sprintf("1 job running, %d queued", pending)
				}
				wait.note(desc, desc)
			case !o.ExitComfyUIIdle:
				say("ComfyUI queue empty; handing off")
				return true
			case session.baseline == nil:
				_, err = session.checkHistory(o.DrainComfyUI, o.APIKey)
				if err != nil {
					if histBad.IsZero() {
						histBad = time.Now()
					}
					if idleAfter > 0 && !session.observed && time.Since(session.granted) >= idleAfter {
						say("no ComfyUI job within %s; handing off", idleAfter)
						return true
					}
					now = fmt.Sprintf("cannot read ComfyUI history (%v); waiting", err)
				} else if session.observed {
					// A baseline obtained after watched work contains that
					// job. Its queue drain is already a completed session.
					say("ComfyUI queue drained after watched work; handing off")
					return true
				} else {
					histBad = time.Time{}
				}
			default:
				newJob, herr := session.checkHistory(o.DrainComfyUI, o.APIKey)
				if herr == nil {
					histBad = time.Time{}
				}
				switch {
				case herr != nil:
					if histBad.IsZero() {
						histBad = time.Now()
					}
					if idleAfter > 0 && !session.observed && time.Since(session.granted) >= idleAfter {
						say("no ComfyUI job within %s; handing off", idleAfter)
						return true
					}
					now = fmt.Sprintf("cannot read ComfyUI history (%v); waiting", herr)
				case newJob:
					return true
				case idleAfter > 0 && !session.observed && time.Since(session.granted) >= idleAfter:
					say("no ComfyUI job within %s; handing off", idleAfter)
					return true
				default:
					now = "waiting for the first ComfyUI job of this session"
				}
			}
		}
		// A history failure cannot prove that a readable busy queue is idle.
		if bound > 0 && ((!queueBad.IsZero() && time.Since(queueBad) >= bound) ||
			(!histBad.IsZero() && idleNow && time.Since(histBad) >= bound)) {
			if o.FailClosed {
				o.refuseDrain(fmt.Sprintf("no readable ComfyUI boundary within %s", bound))
				say("drain refused: no readable ComfyUI boundary within %s; %s keeps its lease", bound, o.Engine)
				return false
			}
			say("no readable ComfyUI boundary within %s; handing off", bound)
			return true
		}
		if now != last {
			say("%s", now)
			last = now
		}
		// DrainMax bounds a requested drain, not the first-job detector.
		if !o.ExitComfyUIIdle && wait.tick(say) {
			if o.FailClosed {
				o.refuseDrain("still busy after the drain wait")
			}
			return !o.FailClosed
		}
		select {
		case <-done:
			return false
		case <-time.After(every):
		}
	}
}

// checkHistory captures the baseline on the first successful read.
// /history returns the newest job only. When that job is deleted, an
// older one can have an ID we never saw. Check its time on every read.
// For servers without timestamps, keep using the change of ID.
func (session *comfySession) checkHistory(base, key string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	history, err := comfy.History(httpauth.WithBearer(ctx, key), base)
	if err != nil {
		return false, err
	}
	first := session.baseline == nil
	if first {
		session.baseline = make(map[string]bool, len(history))
	}
	found := false
	for id, record := range history {
		if session.baseline[id] {
			continue
		}
		current, dated := comfyCompletedAfter(record, session.granted)
		switch {
		case current:
			found = true
		case first:
			session.baseline[id] = true
		case !dated:
			found = true
		}
	}
	return found, nil
}

// comfyCompletedAfter reports whether a terminal event belongs to this
// grant and whether the record carries a completion time at all.
func comfyCompletedAfter(raw json.RawMessage, since time.Time) (current, dated bool) {
	var record struct {
		Status struct {
			Messages [][]json.RawMessage `json:"messages"`
		} `json:"status"`
	}
	if json.Unmarshal(raw, &record) != nil {
		return false, false
	}
	for _, message := range record.Status.Messages {
		if len(message) != 2 {
			continue
		}
		var event string
		if json.Unmarshal(message[0], &event) != nil ||
			(event != "execution_success" && event != "execution_error" && event != "execution_interrupted") {
			continue
		}
		var detail struct {
			Timestamp int64 `json:"timestamp"`
		}
		if json.Unmarshal(message[1], &detail) == nil && detail.Timestamp != 0 {
			dated = true
			completed := time.UnixMilli(detail.Timestamp)
			if completed.After(since) && !completed.After(time.Now()) {
				return true, true
			}
		}
	}
	return false, dated
}

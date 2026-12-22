// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/eventlog"
	"github.com/T-Crypt/berth/internal/proto"
	"github.com/T-Crypt/berth/internal/redact"
	"github.com/T-Crypt/berth/internal/server"
)

// reportDoc is what `berth report --format json|yaml` prints.
type reportDoc struct {
	Path   string   `json:"path" yaml:"path"`
	Files  []string `json:"files" yaml:"files"`
	Doctor string   `json:"doctor" yaml:"doctor"` // the status berth doctor gave
	Events int      `json:"events" yaml:"events"`
}

type reportView struct{ doc reportDoc }

func (v reportView) Data() any { return v.doc }

func (v reportView) Human(c *Context, ok bool) error {
	c.Printf("%s Report written to %s\n", c.Style.OK(markOK), v.doc.Path)
	for _, f := range v.doc.Files {
		c.Bullet("%s", f)
	}
	c.Bullet("Names, paths, commands and keys are hidden. Read the files before you post them.")
	return nil
}

func runReport(c *Context) int {
	fs := c.FlagSet()
	sock := fs.String("socket", defaultSocket(), "berthd socket ($BERTH_SOCKET)")
	cfgPath := fs.String("config", config.DefaultPath(), "berth.toml ($BERTH_CONFIG; missing = built-in defaults)")
	eventsFile := fs.String("events", defaultStateFile("events.jsonl"), "the event file, read when berthd does not answer")
	out := fs.String("out", "", "directory to create for the report (default berth-report-DATE-TIME here)")
	if code, done := c.Parse(fs); done {
		return code
	}
	if code, done := c.noArgs(); done {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dir := *out
	if dir == "" {
		dir = "berth-report-" + time.Now().Format("20060102-150405")
	}
	d := diagnose(ctx, c, *cfgPath, *sock)
	events := recentEvents(*sock, *eventsFile, d.status != nil)
	files, err := reportFiles(c, d, events)
	if err != nil {
		return c.fail(Systemf("report: %v", err))
	}
	if err := writeReport(dir, files); err != nil {
		return c.fail(Systemf("%v", err).WithHint("--out names a directory that does not exist yet"))
	}
	doc := reportDoc{Path: dir, Doctor: d.doc.Status, Events: len(events)}
	for _, f := range files {
		doc.Files = append(doc.Files, f.name)
	}
	return c.Write(reportView{doc: doc}, nil)
}

type reportFile struct {
	name string
	body []byte
}

// reportFiles is the report's content. Every byte of it comes from the
// doctor's own lines or through one redact.Names.
func reportFiles(c *Context, d *diagnosis, events []proto.Event) ([]reportFile, error) {
	names := redact.NewNames(d.cfg, d.status, events)

	var doctor bytes.Buffer
	if err := (doctorView{doc: d.doc}).Human(&Context{Out: &doctor}, true); err != nil {
		return nil, err
	}
	var status bytes.Buffer
	var st any = map[string]string{"error": "daemon not running"}
	if d.status != nil {
		st = names.Status(d.status)
	}
	if err := encode(&status, FormatJSON, st); err != nil {
		return nil, err
	}
	var log bytes.Buffer
	enc := json.NewEncoder(&log)
	enc.SetEscapeHTML(false)
	for _, e := range events {
		if err := enc.Encode(names.Event(e)); err != nil {
			return nil, err
		}
	}
	cfg, err := names.Config(d.cfg)
	if err != nil {
		return nil, err
	}
	head := "# berth.toml as Berth reads it, defaults included. [hidden] marks a value that is set.\n"
	if d.cfgErr != nil {
		head = "# berth.toml does not load (see doctor.txt). This is the part Berth could read.\n"
	}
	return []reportFile{
		{"doctor.txt", doctor.Bytes()},
		{"status.json", status.Bytes()},
		{"events.jsonl", log.Bytes()},
		{"berth.toml", append([]byte(head), cfg...)},
	}, nil
}

// writeReport creates dir for its owner alone and fills it. It never writes
// into a directory that was there before.
func writeReport(dir string, files []reportFile) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	for _, f := range files {
		if err := writePrivate(filepath.Join(dir, f.name), f.body); err != nil {
			return errors.Join(err, os.RemoveAll(dir))
		}
	}
	return nil
}

func writePrivate(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(body)
	return errors.Join(err, f.Close())
}

// recentEvents is berthd's kept events, or the event file's when it is down:
// the last thing a daemon wrote is what a report about its death needs.
func recentEvents(sock, file string, up bool) []proto.Event {
	if !up {
		events, _ := eventlog.Read(file)
		return events
	}
	conn, raw, err := server.Dial(sock)
	if err != nil {
		return nil
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(statusTimeout))
	if conn.Send(proto.Msg{Op: proto.OpEvents}) != nil {
		return nil
	}
	var events []proto.Event
	for {
		m, err := conn.Recv()
		if err != nil {
			return events
		}
		if m.Event != nil {
			events = append(events, *m.Event)
		}
	}
}

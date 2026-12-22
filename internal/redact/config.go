// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package redact

import (
	"bytes"
	"reflect"
	"slices"

	"github.com/BurntSushi/toml"

	"github.com/T-Crypt/berth/internal/claims"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/proto"
)

// texts are the string keys of berth.toml that say something without giving
// a value away, each with what it may show. A string key that is not listed
// prints as Hidden, so the reader still sees that it is set. That covers the
// environment variable and file names of a credential too: a person who
// pastes the key itself into api_key_env must not find it in a report.
var texts = map[string]func(*Names, string) string{
	"engine.name":          (*Names).Name,
	"engine.fallback":      (*Names).Name,
	"priority.order":       (*Names).Name,
	"claim.name":           (*Names).Name,
	"engine.type":          oneOf(config.Types...),
	"engine.kind":          oneOf(config.Kinds...),
	"engine.priority":      oneOf("batch", "interactive", "foreground"),
	"engine.on_busy":       oneOf("wait", "queue"),
	"engine.park":          oneOf("off", "hook", "checkpoint"),
	"engine.lend":          oneOf("off", "hook"),
	"notify.level":         oneOf("error", "info"),
	"claim.action":         oneOf(claims.ActionHold, claims.ActionTrack),
	"library.root.shelf":   oneOf("text", "chat", "image", "audio"),
	"library.root.shared":  oneOf("windows", "linux"),
	"engine.gpu":           plain(Card),
	"claim.gpu":            plain(Card),
	"engine.url":           plain(URL),
	"engine.drain_slots":   plain(URL),
	"engine.drain_comfyui": plain(URL),
	"engine.park_url":      plain(URL),
	"engine.resume_url":    plain(URL),
	"engine.lend_url":      plain(URL),
	"engine.gui":           plain(URL),
	"peer.url":             plain(URL),
	"engine.front":         plain(Addr),
	"metrics.listen":       plain(Addr),
	"harbor.listen":        plain(Addr),
	"gateway.listen":       plain(Addr),
}

func oneOf(allowed ...string) func(*Names, string) string {
	return plain(func(s string) string { return OneOf(s, allowed...) })
}

func plain(f func(string) string) func(*Names, string) string {
	return func(_ *Names, s string) string { return f(s) }
}

// Config is cfg as TOML with every value that could identify a person, a
// machine or a credential hidden. Numbers, switches and durations stay.
func (n *Names) Config(cfg config.Config) ([]byte, error) {
	tree := n.table(reflect.ValueOf(cfg), "")
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(tree); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// table is one struct as a TOML table, without the keys nobody set.
func (n *Names) table(v reflect.Value, path string) map[string]any {
	out := map[string]any{}
	for i := range v.NumField() {
		key := tomlKey(v.Type().Field(i))
		if key == "" {
			continue
		}
		p := key
		if path != "" {
			p = path + "." + key
		}
		if x := n.value(v.Field(i), p); x != nil {
			out[key] = x
		}
	}
	return out
}

// value is one key's value, nil when it is unset or of a kind this function
// does not know to be safe.
func (n *Names) value(v reflect.Value, path string) any {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		// A pointer keeps an explicit zero apart from a missing key.
		switch e := v.Elem(); e.Kind() {
		case reflect.Bool, reflect.Int, reflect.Float64:
			return e.Interface()
		default:
			if d, ok := e.Interface().(config.Duration); ok {
				return d.String()
			}
			return n.value(e, path)
		}
	}
	if v.IsZero() {
		return nil
	}
	switch x := v.Interface().(type) {
	case config.Duration:
		return x.String()
	case proto.Window:
		return x.String()
	}
	switch v.Kind() {
	case reflect.Bool, reflect.Int, reflect.Uint64, reflect.Float64:
		return v.Interface()
	case reflect.String:
		return n.text(v.String(), path)
	case reflect.Struct:
		if t := n.table(v, path); len(t) > 0 {
			return t
		}
	case reflect.Slice:
		return n.list(v, path)
	case reflect.Map:
		m, ok := v.Interface().(map[string]string)
		if !ok {
			return nil
		}
		out := map[string]any{}
		for k := range m {
			if slices.Contains(config.MapFields, k) {
				out[k] = Hidden
			}
		}
		return out
	}
	return nil
}

func (n *Names) list(v reflect.Value, path string) any {
	switch v.Type().Elem().Kind() {
	case reflect.Struct:
		out := make([]map[string]any, v.Len())
		for i := range out {
			out[i] = n.table(v.Index(i), path)
		}
		return out
	case reflect.String:
		out := make([]string, v.Len())
		for i := range out {
			out[i] = n.text(v.Index(i).String(), path)
		}
		return out
	case reflect.Int, reflect.Uint64:
		out := make([]any, v.Len())
		for i := range out {
			out[i] = v.Index(i).Interface()
		}
		return out
	}
	return nil
}

func (n *Names) text(s, path string) string {
	if show, ok := texts[path]; ok {
		return show(n, s)
	}
	return Hidden
}

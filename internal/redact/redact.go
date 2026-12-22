// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

// Package redact turns what Berth knows about a node into text a person can
// paste into a public issue. It is an allow-list throughout: a value is kept
// when this package knows it is safe (a number, one of Berth's own words, a
// loopback address), and everything else is hidden. A new config field, a new
// status field or a new message is therefore hidden until someone allows it
// here, never published by accident.
package redact

import (
	"net"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/T-Crypt/berth/internal/claims"
	"github.com/T-Crypt/berth/internal/config"
	"github.com/T-Crypt/berth/internal/gpu"
	"github.com/T-Crypt/berth/internal/proto"
)

// Hidden stands where a value was removed.
const Hidden = "[hidden]"

// maxText is how much of one message is read: Berth's own are short.
const maxText = 4 << 10

// Names maps the names a node uses (engines, claims, lease families) to
// aliases that say which one it is without saying what it is called. An
// engine in berth.toml is engine[N], the way berth config check numbers it.
// The same Names must serve every part of one report, so they agree.
type Names struct {
	alias map[string]string
	other int
	re    *regexp.Regexp // every known name, longest first
}

// NewNames numbers the engines and claims of cfg, then every other name st
// and events carry.
func NewNames(cfg config.Config, st *proto.Status, events []proto.Event) *Names {
	n := &Names{alias: map[string]string{}}
	for _, own := range []string{"hold", "claim", proto.GroupVFIO} {
		n.alias[own] = own
	}
	for i, e := range cfg.Engine {
		n.set(e.Name, "engine["+strconv.Itoa(i)+"]")
	}
	for i, r := range cfg.Claim {
		n.set(r.Name, "claim["+strconv.Itoa(i)+"]")
		n.set("claim:"+r.Name, "claim["+strconv.Itoa(i)+"]")
	}
	for _, r := range claims.Builtin() {
		n.set(r.Name, r.Name)
		n.set("claim:"+r.Name, "claim:"+r.Name)
	}
	if st != nil {
		for _, e := range st.Engines {
			n.add(e.Name)
		}
		for _, l := range slices.Concat(st.Leases, st.Waiting) {
			n.add(l.Engine)
			n.add(l.Group)
		}
		for _, c := range st.Claims {
			n.add(c.Name)
		}
		for _, s := range st.Squatters {
			n.add(s.Run)
		}
	}
	for _, e := range events {
		n.add(e.Engine)
	}
	var all []string
	for name := range n.alias {
		all = append(all, name)
	}
	// Longest first, so a name that starts with another is matched whole.
	sort.Slice(all, func(i, j int) bool {
		if len(all[i]) != len(all[j]) {
			return len(all[i]) > len(all[j])
		}
		return all[i] < all[j]
	})
	for i := range all {
		all[i] = regexp.QuoteMeta(all[i])
	}
	n.re = regexp.MustCompile(strings.Join(all, "|"))
	return n
}

func (n *Names) set(name, alias string) {
	if _, known := n.alias[name]; name != "" && !known {
		n.alias[name] = alias
	}
}

func (n *Names) add(name string) {
	if _, known := n.alias[name]; name != "" && !known {
		n.other++
		n.alias[name] = "other-" + strconv.Itoa(n.other)
	}
}

// Name is the alias of one name, Hidden for a name nothing listed.
func (n *Names) Name(s string) string {
	if s == "" {
		return ""
	}
	if a, ok := n.alias[s]; ok {
		return a
	}
	return Hidden
}

// Lease is a lease ID with its engine's name replaced: berthd makes them
// from the name and a number.
func (n *Names) Lease(id string) string {
	if id == "" {
		return ""
	}
	i := strings.LastIndexByte(id, '-')
	if i < 0 || !number.MatchString(id[i+1:]) {
		return Hidden
	}
	return n.Name(id[:i]) + id[i:]
}

var (
	number   = regexp.MustCompile(`^\d{1,7}$`)
	quantity = regexp.MustCompile(`^[-+~]?\d{1,7}(\.\d{1,3})?(%|x|ms|s|m|h|C|W|MiB|GiB|GB)?$`)
	duration = regexp.MustCompile(`^-?(\d{1,4}h)?(\d{1,2}m)?(\d{1,2}(\.\d{1,9})?s)?$`)
	hours    = regexp.MustCompile(`^\d{2}:\d{2}(-\d{2}:\d{2})?$`)
	aliased  = regexp.MustCompile(`^((engine|claim|peer)\[\d{1,4}\]|other-\d{1,5})(-\d{1,7})?$`)
	keyIndex = regexp.MustCompile(`\[\d{1,4}\]`)
	cardName = regexp.MustCompile(`^gpu\d{1,3}$`)
	loopback = regexp.MustCompile(`^(127\.0\.0\.1|localhost|\[::1\]):\d{1,5}$`)
	quoted   = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|`[^`]*`")
	version  = regexp.MustCompile(`^(dev|test|v?\d{1,4}\.\d{1,4}\.\d{1,4}(-(rc|beta|alpha)\.?\d{1,3})?(-(\d{1,4}\.)?\d{14}-[0-9a-f]{12})?(\+dirty)?)$`)
	repeated = regexp.MustCompile(`\[hidden\](?:[ ,]+\[hidden\])+`)
)

// vocabulary is words as a set, plus the schema of berth.toml: its keys and
// the values a key with a fixed list takes.
var vocabulary = func() map[string]bool {
	v := map[string]bool{}
	for _, w := range strings.Fields(words) {
		v[w] = true
	}
	for k := range schema {
		v[k] = true
	}
	for _, list := range [][]string{config.Types, config.Kinds} {
		for _, w := range list {
			v[w] = true
		}
	}
	for _, r := range claims.Builtin() {
		v[r.Name], v["claim:"+r.Name] = true, true
	}
	v["http(s)://host:port"], v["RDNA3/RDNA4"] = true, true
	return v
}()

// schema is every key berth.toml has.
var schema = func() map[string]bool {
	keys := map[string]bool{}
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return
		}
		for i := range t.NumField() {
			if key := tomlKey(t.Field(i)); key != "" {
				keys[key] = true
				walk(t.Field(i).Type)
			}
		}
	}
	walk(reflect.TypeFor[config.Config]())
	return keys
}()

func tomlKey(f reflect.StructField) string {
	key, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
	if key == "-" {
		return ""
	}
	return key
}

// schemaPath is a dotted key of berth.toml, such as engine[0].url.
func schemaPath(s string) bool {
	for _, part := range strings.Split(keyIndex.ReplaceAllString(s, ""), ".") {
		if !schema[part] {
			return false
		}
	}
	return true
}

func safeWord(w string) bool {
	return vocabulary[w] || quantity.MatchString(w) || duration.MatchString(w) || hours.MatchString(w) ||
		aliased.MatchString(w) || cardName.MatchString(w) || loopback.MatchString(w) || schemaPath(w) || w == Hidden
}

// punctuation is what may surround a word without being part of it.
const punctuation = ".,;:()[]{}!?'\"`=*<>"

// Text keeps the words of a message Berth or the system wrote and hides the
// rest: quoted values, paths, URLs, command lines, names.
func (n *Names) Text(s string) string {
	if len(s) > maxText {
		s = s[:maxText]
	}
	s = n.replace(s)
	s = quoted.ReplaceAllStringFunc(s, func(q string) string {
		if in := q[1 : len(q)-1]; aliased.MatchString(in) || in != "" && schemaPath(in) {
			return in
		}
		return Hidden
	})
	fields := strings.Fields(s)
	for i, w := range fields {
		if safeWord(w) || strings.Trim(w, punctuation+"-+/|") == "" {
			continue
		}
		fields[i] = around(w)
	}
	return repeated.ReplaceAllString(strings.Join(fields, " "), Hidden)
}

// around hides w unless what is left without its punctuation is safe. The
// brackets of an alias are part of it, so each side is tried in turn.
func around(w string) string {
	left := len(w) - len(strings.TrimLeft(w, punctuation))
	right := len(strings.TrimRight(w, punctuation))
	for end := len(w); end >= right && end > left; end-- {
		for start := 0; start <= left; start++ {
			if safeWord(w[start:end]) {
				return w
			}
		}
	}
	if left >= right {
		return w
	}
	tail := ""
	if last := w[len(w)-1]; last == ':' || last == ';' || last == ',' {
		tail = string(last)
	}
	return Hidden + tail
}

// replace puts the alias in the place of every known name that stands alone.
func (n *Names) replace(s string) string {
	var b strings.Builder
	at := 0
	for _, m := range n.re.FindAllStringIndex(s, -1) {
		if m[0] > 0 && wordByte(s[m[0]-1]) || m[1] < len(s) && wordByte(s[m[1]]) {
			continue
		}
		b.WriteString(s[at:m[0]])
		b.WriteString(n.alias[s[m[0]:m[1]]])
		at = m[1]
	}
	return b.String() + s[at:]
}

func wordByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

// URL keeps a URL's scheme, a loopback host and the port. User info, path,
// query and any other host are hidden.
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Hidden
	}
	out := u.Scheme + "://" + host(u.Hostname())
	if p, err := strconv.ParseUint(u.Port(), 10, 16); err == nil {
		out += ":" + strconv.FormatUint(p, 10)
	}
	if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		out += "/" + Hidden
	}
	return out
}

// Addr is URL for a host:port listen address.
func Addr(raw string) string {
	h, port, err := net.SplitHostPort(raw)
	if err != nil {
		return Hidden
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return Hidden
	}
	return host(h) + ":" + strconv.FormatUint(p, 10)
}

func host(h string) string {
	switch h {
	case "localhost", "127.0.0.1", "0.0.0.0":
		return h
	case "::1", "::":
		return "[" + h + "]"
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return "loopback"
	}
	return "other-host"
}

// Version keeps a release version, the only shape Berth's build gives one.
func Version(s string) string { return keep(s, version.MatchString(s)) }

// Card keeps a card's name on its node or its PCI address.
func Card(s string) string { return keep(s, len(s) <= 256 && gpu.CheckCard(s) == nil) }

// OneOf keeps s when it is one of allowed.
func OneOf(s string, allowed ...string) string { return keep(s, slices.Contains(allowed, s)) }

func keep(s string, ok bool) string {
	if ok || s == "" {
		return s
	}
	return Hidden
}

// gpuWord is a word of a card's product name as the drivers print it.
var gpuWord = regexp.MustCompile(`^(NVIDIA|GeForce|RTX|GTX|Quadro|Tesla|TITAN|AMD|Radeon|RX|PRO|Pro|Ti|SUPER|Super|Max-Q|Laptop|GPU|APU|` +
	`Ada|Generation|Graphics|Blackwell|Workstation|Server|Edition|Instinct|RDNA[34]|XTX?|GRE|D|V|SFF|PCIe|SXM\d|HBM\d|` +
	`[A-Z]{0,2}\d{2,4}[A-Z]{0,3}(-SXM\d)?(-PCIE)?(-\d{2,3}GB)?|\d{1,3}GB|\([0-9A-F]{4}:[0-9A-F]{4}\))$`)

// GPUName keeps the words of a card's product name.
func GPUName(s string) string {
	fields := strings.Fields(s)
	for i, w := range fields {
		if !gpuWord.MatchString(w) {
			fields[i] = Hidden
		}
	}
	return strings.Join(fields, " ")
}

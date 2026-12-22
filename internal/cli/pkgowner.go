// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// systemPackage is the distribution package that owns a berth binary.
type systemPackage struct {
	Manager string // dpkg, rpm or pacman
	Name    string
	Suffix  string // what the release's asset for this manager ends in
	Install string // the command that installs a downloaded package file
}

// packageQueries ask each package manager who owns a file. Each prints the
// owner and exits 0, or exits non-zero when no package owns the file.
var packageQueries = []struct {
	argv  []string
	owner func(out string) string
	pkg   systemPackage
}{
	{
		argv: []string{"dpkg-query", "--search"},
		// "berth: /usr/bin/berth", or "berth:arm64: /usr/bin/berth".
		owner: func(out string) string { name, _, _ := strings.Cut(out, ":"); return name },
		pkg:   systemPackage{Manager: "dpkg", Suffix: ".deb", Install: "sudo dpkg -i"},
	},
	{
		argv:  []string{"rpm", "-qf", "--queryformat", "%{NAME}\n"},
		owner: func(out string) string { return out },
		pkg:   systemPackage{Manager: "rpm", Suffix: ".rpm", Install: "sudo dnf install"},
	},
	{
		argv:  []string{"pacman", "-Qqo"},
		owner: func(out string) string { return out },
		pkg:   systemPackage{Manager: "pacman", Suffix: ".pkg.tar.zst", Install: "sudo pacman -U"},
	},
}

// runPackageQuery is the seam a test replaces, so a test never asks the
// machine's own package manager.
var runPackageQuery = func(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

// owningPackage is the package that installed the binary at exe. Packages
// put berth in /usr/bin, so a binary anywhere else is the operator's own
// and no package manager is asked.
func owningPackage(ctx context.Context, exe string) (systemPackage, bool) {
	if runtime.GOOS != "linux" || filepath.ToSlash(filepath.Dir(exe)) != "/usr/bin" {
		return systemPackage{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, q := range packageQueries {
		out, err := runPackageQuery(ctx, q.argv[0], append(q.argv[1:len(q.argv):len(q.argv)], exe)...)
		if err != nil {
			continue // not installed here, or no package owns the file
		}
		line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
		if name := strings.TrimSpace(q.owner(line)); name != "" {
			p := q.pkg
			p.Name = name
			return p, true
		}
	}
	return systemPackage{}, false
}

// asset is the release's package file for this machine and manager.
func (p systemPackage) asset() string {
	return "berth-" + runtime.GOOS + "-" + runtime.GOARCH + p.Suffix
}

// updateHint says how to move the package to the release: the file to
// download when the release publishes one for this manager, else the
// manager itself.
func (p systemPackage) updateHint(assets map[string]string) string {
	url, ok := assets[p.asset()]
	if !ok {
		return "update the " + p.Name + " package the way you installed it"
	}
	return "download " + url + " and SHA256SUMS, check the sum, then run: " + p.Install + " ./" + p.asset()
}

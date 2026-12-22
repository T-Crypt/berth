// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// deviceNodes counts the nodes an engine opens to use a card, and those this
// user may not read and write. It asks the kernel and opens none of them.
func deviceNodes(amd bool) (found, blocked int) {
	globs := []string{"/dev/nvidia[0-9]*", "/dev/nvidiactl", "/dev/nvidia-uvm"}
	if amd {
		globs = []string{"/dev/kfd", "/dev/dri/renderD*"}
	}
	for _, g := range globs {
		nodes, _ := filepath.Glob(g)
		for _, n := range nodes {
			found++
			if unix.Access(n, unix.R_OK|unix.W_OK) != nil {
				blocked++
			}
		}
	}
	return found, blocked
}

// cgroup2 is whether this process has a cgroup v2 path, the line Berth reads
// an engine's scope from.
func cgroup2() bool {
	b, err := os.ReadFile("/proc/self/cgroup")
	return err == nil && strings.Contains("\n"+string(b), "\n0::")
}

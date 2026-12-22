// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package cli

func deviceNodes(bool) (found, blocked int) { return 0, 0 }

func cgroup2() bool { return false }

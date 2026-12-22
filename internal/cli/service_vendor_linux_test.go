// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A fresh account has no ~/.config/systemd/user; the install creates it.
func TestServiceInstallLinuxCreatesTheUnitDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "systemd", "user")
	ops, _ := fakeOps(t, dir, nil)
	if _, e := serviceInstall(context.Background(), ops, serviceUnits("/usr/bin/berth", false, false), false); e != nil {
		t.Fatalf("install failed: %v", e)
	}
	if !fileExists(filepath.Join(dir, "berthd.service")) {
		t.Error("the unit file is not there")
	}
}

func TestServiceVendorUnitLinux(t *testing.T) {
	vendor := t.TempDir()
	path := seedUnit(t, vendor, "berthd", "x")
	ops, calls := fakeOps(t, t.TempDir(), func(a argv) (string, error) {
		if a.args[1] == "is-active" && a.args[2] != "berthd" {
			return "inactive\n", errors.New("exit status 3")
		}
		return "active\n", nil
	})
	ops.vendorDir = vendor

	doc, e := serviceStatus(context.Background(), ops, allUnits())
	if e != nil {
		t.Fatal(e)
	}
	if u := doc.Units[0]; !u.Installed || !u.Running || u.Target != path {
		t.Errorf("a package's running unit reads as installed, got %+v", u)
	}

	*calls = nil
	doc, e = serviceUninstall(context.Background(), ops, allUnits(), false)
	if e != nil {
		t.Fatal(e)
	}
	if (*calls)[0].String() != "systemctl --user disable --now berthd" {
		t.Errorf("the package's unit is stopped, got %v", *calls)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the package's file stays: %v (%+v)", err, doc.Units[0])
	}
}

// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/T-Crypt/berth/internal/update"
)

// fakePackageQuery answers for one package manager; the others are not
// installed. asked collects the files the query named.
func fakePackageQuery(t *testing.T, manager, out string) *[]string {
	t.Helper()
	var asked []string
	prev := runPackageQuery
	runPackageQuery = func(_ context.Context, name string, args ...string) (string, error) {
		asked = append(asked, name+" "+args[len(args)-1])
		if name != manager {
			return "", errors.New("executable file not found in $PATH")
		}
		return out, nil
	}
	t.Cleanup(func() { runPackageQuery = prev })
	return &asked
}

func TestOwningPackage(t *testing.T) {
	cases := []struct{ query, out, manager, name string }{
		{"dpkg-query", "berth: /usr/bin/berth\n", "dpkg", "berth"},
		{"dpkg-query", "berth:arm64: /usr/bin/berth\n", "dpkg", "berth"},
		{"rpm", "berth\n", "rpm", "berth"},
		{"pacman", "berth-bin\n", "pacman", "berth-bin"},
	}
	for _, tc := range cases {
		fakePackageQuery(t, tc.query, tc.out)
		p, ok := owningPackage(context.Background(), "/usr/bin/berth")
		if !ok || p.Manager != tc.manager || p.Name != tc.name {
			t.Errorf("%s printed %q: got %+v, %v", tc.query, tc.out, p, ok)
		}
	}

	fakePackageQuery(t, "none", "")
	if p, ok := owningPackage(context.Background(), "/usr/bin/berth"); ok {
		t.Errorf("a file no package owns has no package, got %+v", p)
	}

	asked := fakePackageQuery(t, "dpkg-query", "berth: /usr/bin/berth\n")
	if p, ok := owningPackage(context.Background(), "/home/u/.local/bin/berth"); ok || len(*asked) != 0 {
		t.Errorf("a binary outside /usr/bin asks nobody, got %+v after %v", p, *asked)
	}
}

func TestUpdateLeavesAPackagedBinary(t *testing.T) {
	srv := releaseServer(t, "v0.3.1", "the binary", correctSums("the binary"))
	prev := update.APIURL
	update.APIURL = srv.URL + "/api"
	t.Cleanup(func() { update.APIURL = prev })
	prevExe := currentExecutable
	currentExecutable = func() (string, error) { return "/usr/bin/berth", nil }
	t.Cleanup(func() { currentExecutable = prevExe })
	fakePackageQuery(t, "pacman", "berth\n")

	code, _, errOut := runUpdateCLI(t, "0.3.0", "--yes", "--force")
	if code != ExitFail {
		t.Fatalf("a packaged binary is refused, code %d\n%s", code, errOut)
	}
	for _, want := range []string{"/usr/bin/berth", "berth package (pacman)", "the way you installed it"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("the refusal misses %q:\n%s", want, errOut)
		}
	}

	code, out, _ := runUpdateCLI(t, "0.3.0", "--check")
	if code != ExitOK || !strings.Contains(out, "berth package (pacman)") {
		t.Errorf("--check names the package, code %d:\n%s", code, out)
	}
	if strings.Contains(out, "run `berth update`") {
		t.Errorf("--check sends the operator to a command that refuses:\n%s", out)
	}
}

func TestPackageUpdateHintNamesTheAsset(t *testing.T) {
	p := systemPackage{Manager: "dpkg", Name: "berth", Suffix: ".deb", Install: "sudo dpkg -i"}
	got := p.updateHint(map[string]string{p.asset(): "https://example.com/" + p.asset()})
	for _, want := range []string{"https://example.com/" + p.asset(), "SHA256SUMS", "sudo dpkg -i ./" + p.asset()} {
		if !strings.Contains(got, want) {
			t.Errorf("the hint misses %q: %s", want, got)
		}
	}
}

func TestUpdateWithoutWriteAccessSaysSo(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	srv := releaseServer(t, "v0.3.1", "the binary", correctSums("the binary"))
	prev := update.APIURL
	update.APIURL = srv.URL + "/api"
	t.Cleanup(func() { update.APIURL = prev })
	dir := t.TempDir()
	target := filepath.Join(dir, "berth")
	if err := os.WriteFile(target, []byte("the old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	prevExe := currentExecutable
	currentExecutable = func() (string, error) { return target, nil }
	t.Cleanup(func() { currentExecutable = prevExe })

	code, _, errOut := runUpdateCLI(t, "0.3.0", "--yes")
	if code != ExitSystem || !strings.Contains(errOut, "you cannot write to "+dir) {
		t.Errorf("the refusal names the directory, code %d:\n%s", code, errOut)
	}
}

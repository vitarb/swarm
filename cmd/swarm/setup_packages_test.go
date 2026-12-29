package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDistroPackages(t *testing.T) {
	missing := []doctorFinding{
		{Name: "git", Package: "git"},
		{Name: "bwrap", Package: "bubblewrap"},
		{Name: "pasta", Package: "passt"},
	}
	for _, tc := range []struct {
		release, want string
	}{
		{"ID=debian\n", "sudo apt install git bubblewrap passt"},
		{"NAME=Ubuntu\nID=\"ubuntu\"\nID_LIKE=debian", "sudo apt install git bubblewrap passt"},
		{"ID='fedora'\n", "sudo dnf install git bubblewrap passt"},
		{"ID_LIKE=debian\nID=arch\n", "sudo pacman -S --needed git bubblewrap passt"},
		{"ID=derivative\nID_LIKE=\"linux arch fedora\"", "sudo pacman -S --needed git bubblewrap passt"},
		{"ID=unsupported", ""},
		{"ID=$(echo ubuntu)", ""},
		{"", ""},
	} {
		got := distroPackages(tc.release, missing)
		if strings.Join(got, " ") != tc.want {
			t.Errorf("os-release %q produced %q, want %q", tc.release, got, tc.want)
		}
	}
}

func TestDistroPackagesOnlyMissing(t *testing.T) {
	findings := []doctorFinding{
		{Name: "git", Level: "fail", Detail: "2.39 found"},
		{Name: "bwrap", Level: "fail", Detail: "user namespace probe failed"},
		{Name: "pasta", Level: "fail", Detail: "sandbox probe failed"},
	}
	if got := distroPackages("ID=debian", findings); got != nil {
		t.Fatalf("unexpected install for existing tools %q", got)
	}
	pkg := doctorFinding{Name: "pasta", Level: "fail", Package: "passt"}
	if got := distroPackages("ID=debian", append(findings[:2], pkg, pkg)); strings.Join(got, " ") != "sudo apt install passt" {
		t.Fatalf("expected only missing package once, got %q", got)
	}
}

func TestInstallPackagesNeedsTTY(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	for _, f := range []*os.File{nil, r} {
		if err := installPackages(nil, f); err == nil || !strings.Contains(err.Error(), "terminal") {
			t.Fatalf("without a terminal, got %v", err)
		}
	}
}

func TestAPTIndex(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"lock", "mirror_InRelease", "mirror_binary-amd64_Packages.lz4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		if hasAPTIndex(dir) != strings.Contains(name, "Packages") {
			t.Fatalf("unexpected package index detection after creating %s", name)
		}
	}
}

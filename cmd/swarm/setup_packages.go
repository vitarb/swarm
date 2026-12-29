package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// packagePlan only proposes packages that host probes identified as missing.
// A failed sandbox or an old Git needs separate diagnosis, not a reinstall.
func packagePlan(findings []doctorFinding) []string {
	release, err := os.ReadFile("/etc/os-release")
	if errors.Is(err, os.ErrNotExist) {
		release, _ = os.ReadFile("/usr/lib/os-release")
	}
	return distroPackages(string(release), findings)
}

func distroPackages(release string, findings []doctorFinding) []string {
	var packages []string
	for _, f := range findings {
		if f.Package != "" && !slices.Contains(packages, f.Package) {
			packages = append(packages, f.Package)
		}
	}
	if len(packages) == 0 {
		return nil
	}

	// Read the two identifiers as data. Never source os-release or interpolate
	// its values into the command. Prefer ID, then ID_LIKE in declared order.
	var id, like string
	for line := range strings.Lines(release) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "ID":
			id = strings.Trim(value, `"'`)
		case "ID_LIKE":
			like = strings.Trim(value, `"'`)
		}
	}
	for _, family := range append([]string{id}, strings.Fields(like)...) {
		switch family {
		case "debian", "ubuntu":
			return append([]string{"sudo", "apt", "install"}, packages...)
		case "fedora":
			return append([]string{"sudo", "dnf", "install"}, packages...)
		case "arch":
			return append([]string{"sudo", "pacman", "-S", "--needed"}, packages...)
		}
	}
	return nil
}

// installPackages runs a plan that the user explicitly approved in setup.
// Neither sudo nor its target should resolve through a user-controlled PATH.
func installPackages(args []string, tty *os.File) error {
	if tty == nil || !isTerminal(tty) {
		return errors.New("installing system packages requires an interactive terminal")
	}
	if len(args) < 3 || args[0] != "sudo" {
		return errors.New("missing package installation command")
	}
	cmd := exec.Command("/usr/bin/sudo", "/usr/bin/"+args[1])
	cmd.Args = append(cmd.Args, args[2:]...)
	cmd.Dir = "/"
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	return cmd.Run()
}

func (s *setup) offerPackages() error {
	if len(s.Packages) == 0 {
		return nil
	}
	s.say("\nMissing packages\n  %s", strings.Join(s.Packages, " "))
	if !s.confirm("Install these system packages now?") {
		return nil
	}
	if s.Packages[1] == "apt" && !hasAPTIndex("/var/lib/apt/lists") {
		if !s.confirm("No package index found. Run sudo apt update first?") {
			s.say("Skipped package installation. Refresh the index and rerun setup.")
			return nil
		}
		if err := installPackages([]string{"sudo", "apt", "update"}, s.tty); err != nil {
			return fmt.Errorf("apt update failed (%w). Check your repositories and rerun %s setup", err, s.Binary)
		}
	}
	if err := installPackages(s.Packages, s.tty); err != nil {
		hint := map[string]string{"apt": "For stale indexes, run sudo apt update.", "dnf": "Check enabled repositories and refresh metadata with sudo dnf makecache --refresh.", "pacman": "For stale indexes, review a full system update with sudo pacman -Syu."}
		return fmt.Errorf("package installation failed (%w). %s Then rerun %s setup", err, hint[s.Packages[1]], s.Binary)
	}
	return s.probe()
}

func hasAPTIndex(dir string) bool {
	files, _ := filepath.Glob(filepath.Join(dir, "*_Packages*"))
	return len(files) > 0
}

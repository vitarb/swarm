package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/install"
)

type setupReport struct {
	Binary       string                `json:"binary"`
	Version      string                `json:"version"`
	DryRun       bool                  `json:"dry_run"`
	Readiness    string                `json:"readiness"`
	Selected     []string              `json:"selected,omitempty"`
	Integrations []install.Integration `json:"integrations,omitempty"`
	Doctor       *doctorReport         `json:"doctor,omitempty"`
	Packages     []string              `json:"package_command,omitempty"`
	Path         pathPlan              `json:"path"`
	MCP          bool                  `json:"mcp_verified"`
	Next         []string              `json:"next,omitempty"`
	Error        string                `json:"error,omitempty"`
}
type setup struct {
	*cli
	setupReport
	auto, json, bootstrap, binaryOnly, noHooks bool
	tty                                        *os.File
	reader                                     *bufio.Reader
}

func runSetup(c *cli, args []string) int {
	s := &setup{cli: c, setupReport: setupReport{Version: version, Readiness: "unverified"}}
	f := c.flags("setup")
	assistantFlag(f, &s.Selected)
	f.BoolVar(&s.bootstrap, "install-binary", false, "install this release into ~/.local/bin (used by the bootstrap)")
	f.BoolVar(&s.binaryOnly, "binary-only", false, "bootstrap only: skip configuration and host checks")
	f.BoolVar(&s.auto, "yes", false, "apply user integrations without prompts, never run sudo or edit shell profiles")
	f.BoolVar(&s.json, "json", false, "noninteractive preview unless --yes or --binary-only is set")
	f.BoolVar(&s.DryRun, "dry-run", false, "preview without making changes")
	f.BoolVar(&s.noHooks, "no-hooks", false, "skip context hooks")
	if code, ok := c.parse(f, args); !ok {
		return code
	}
	if s.json && !s.auto && !s.binaryOnly {
		s.DryRun = true
	}
	if s.binaryOnly && (!s.bootstrap || len(s.Selected) > 0 || s.noHooks) {
		fmt.Fprintln(c.stderr, "swarm setup: --binary-only is for the release installer without integration flags")
		return exitUsage
	}
	if !s.auto && !s.json && !s.DryRun && !s.binaryOnly {
		if out, ok := c.stdout.(*os.File); ok && isTerminal(out) && (s.bootstrap || isTerminal(os.Stdin)) {
			if tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0); err == nil {
				s.tty = tty
				defer tty.Close()
				s.reader = bufio.NewReader(tty)
			}
		}
	}
	code := exitOK
	if err := s.execute(); err != nil {
		s.Error = err.Error()
		if s.Readiness == "unverified" && s.Doctor == nil {
			s.Readiness = "blocked"
		}
		code = exitError
	}
	if s.json {
		if rc := c.emit(s.setupReport); rc != 0 {
			return rc
		}
	} else {
		if s.Error != "" {
			fmt.Fprintln(c.stderr, "swarm setup:", s.Error)
		}
		for _, line := range s.Next {
			fmt.Fprintln(c.stdout, line)
		}
	}
	return code
}

func (s *setup) say(format string, args ...any) {
	if !s.json {
		fmt.Fprintf(s.stdout, format+"\n", args...)
	}
}

func (s *setup) prompt(label string) string {
	if s.reader == nil {
		return ""
	}
	fmt.Fprint(s.tty, label+" ")
	line, err := s.reader.ReadString('\n')
	if err != nil {
		return "n"
	}
	return strings.ToLower(strings.TrimSpace(line))
}

func (s *setup) confirm(label string) bool {
	switch s.prompt(label + " [y/N]") {
	case "y", "yes":
		return true
	}
	return false
}

func (s *setup) probe() error {
	c := *s.cli
	c.cwd = "/" // Installation is machine-wide. Never take settings from an arbitrary checkout.
	d, err := buildDoctor(&c, false)
	if err != nil {
		return errors.New("cannot load machine configuration; run swarm config check")
	}
	s.Doctor = &d
	s.Packages = packagePlan(d.Host)
	return nil
}

func (s *setup) execute() error {
	if !filepath.IsAbs(s.env("HOME")) {
		return errors.New("set HOME to an absolute path")
	}
	if s.tty == nil && !s.auto && !s.DryRun && !s.binaryOnly {
		return errors.New("no interactive confirmation: pass --dry-run to preview or --yes to apply")
	}
	bin, err := installBinary()
	if err != nil {
		return err
	}
	var r *installReceipt
	if s.bootstrap || bin == userBinary(s.cli) {
		if !s.DryRun {
			unlock, err := lockInstallation(s.cli)
			if err != nil {
				return err
			}
			defer unlock()
		}
		if s.bootstrap {
			r, err = placeBinary(s.cli, bin, s.DryRun)
			bin = userBinary(s.cli)
		} else {
			r, err = readReceipt(s.cli)
			if err == nil && r != nil {
				err = r.verify()
			}
		}
		if err != nil {
			return err
		}
	}
	s.Binary = bin
	s.Path = planPath(s.cli, bin)
	title := "◆  Swarm " + version
	if s.tty != nil && s.env("NO_COLOR") == "" && s.env("TERM") != "dumb" {
		title = "\033[1;36m" + title + "\033[0m"
	}
	s.say("\n%s\n   %s", title, bin)
	if s.Path.Fix != "" {
		s.Next = append(s.Next, "In your current shell: "+s.Path.Fix)
	}
	if s.binaryOnly {
		s.Readiness = "binary_only"
		s.Next = append(s.Next, "Run swarm setup to connect your assistant.")
		return nil
	}
	if err = s.probe(); err != nil {
		return err
	}
	if err = s.offerPackages(); err != nil {
		return err
	}
	return s.connect(r)
}

func (s *setup) connect(r *installReceipt) error {
	o := integrationOptions(s.cli, s.Binary)
	if r != nil {
		o.HookPreferences = r.Harnesses
	}
	o.NoHooks = s.noHooks
	s.Integrations = install.Inspect(o)
	s.chooseDefaults()
	s.showChecks(o)
	if s.tty != nil {
		label := "Connect these assistants? [Y/n, names to change, ? for details]"
		if len(s.Selected) == 0 {
			label = "Enter assistant names to configure, or press Enter to skip:"
		}
		choice := s.prompt(label)
		for choice == "?" {
			s.preview(o)
			choice = s.prompt(label)
		}
		switch {
		case choice == "n" || choice == "no" || choice == "" && len(s.Selected) == 0:
			s.Readiness = "cancelled"
			s.Next = append(s.Next, "No integrations changed. Resume with swarm setup.")
			return nil
		case choice == "y" || choice == "yes" || choice == "":
		default:
			s.Selected = nil
			if err := selectAssistants(&s.Selected, strings.Join(strings.Fields(strings.ReplaceAll(choice, ",", " ")), ",")); err != nil {
				return err
			}
		}
	}
	o.Only = s.Selected
	if err := r.checkProfiles(o.Only, s.Integrations); err != nil {
		return err
	}
	if s.DryRun {
		s.Readiness = "preview"
		s.preview(o)
		return nil
	}
	s.Readiness = "action_required"
	if r != nil && (r.Profile == "" || r.Profile == s.Path.File) && s.Path.File != "" && s.tty != nil {
		s.say("\nAdd to %s:\n%s", s.Path.File, pathBlock(s.Path.File))
		if s.confirm("Update your shell profile?") {
			if err := addPath(s.Path.File); err != nil {
				return err
			}
			r.Profile = s.Path.File
			if err := r.save(s.cli); err != nil {
				return err
			}
		}
	}
	if len(s.Selected) == 0 {
		return errors.New("no assistant selected. Install a supported CLI and sign in, then run swarm setup, or select a lead with --harness")
	}
	for _, i := range s.Integrations {
		if slices.Contains(s.Selected, i.Harness) && i.Conflict {
			return fmt.Errorf("%s: %s. Resolve the conflict and rerun swarm setup", i.Harness, i.Detail)
		}
	}
	var log bytes.Buffer
	o.Out = &log
	o.RequireAll = true
	ok := install.Install(context.Background(), o)
	if err := r.record(s.cli, o, false); err != nil {
		return err
	}
	if !ok {
		if !s.json {
			fmt.Fprint(s.stderr, log.String())
		}
		return errors.New("integration failed; inspect swarm install --dry-run and retry swarm setup")
	}
	return s.verifyConnections(o)
}

func (s *setup) verifyConnections(o install.Options) error {
	s.Integrations = install.Inspect(o)
	var available []string
	for _, i := range s.Integrations {
		if !slices.Contains(s.Selected, i.Harness) {
			continue
		}
		if !i.Installed || (o.WantsHooks(i.Harness) && !i.Hooks) {
			return fmt.Errorf("%s integration is incomplete: %s. Check swarm install --dry-run", i.Harness, i.Detail)
		}
		if i.Available {
			available = append(available, i.Harness)
		} else {
			s.Next = append(s.Next, i.Harness+" CLI not found on PATH. Install it or check its executable location.")
		}
	}
	if err := checkSetupMCP(s.Binary, s.Selected[0]); err != nil {
		return err
	}
	s.MCP = true
	s.say("\n✓ MCP handshake and tool discovery passed")
	if len(available) > 0 {
		s.Next = append(s.Next, "Restart "+strings.Join(available, ", ")+" to load Swarm.")
	}
	if slices.Contains(available, "codex") && o.WantsHooks("codex") {
		s.Next = append(s.Next, "In Codex, review the Swarm hook with /hooks.")
	}
	if !s.Doctor.OK {
		s.Readiness = s.Doctor.Readiness
		return errors.New(s.Doctor.Summary + " Run swarm doctor after correcting the checks above.")
	}
	if s.Path.Problem != "" {
		return errors.New(s.Path.Problem)
	}
	if len(available) != len(s.Selected) {
		return errors.New("some selected assistants are missing from PATH")
	}
	s.Readiness = "ready"
	s.say("✓ Swarm is ready")
	s.Next = append(s.Next, "", "Try this in a trusted project:", "  Call swarm_status, then use spawn_flow with preview: true to preview", "  implement-accept for a small bug fix. Show the builder, reviewer and", "  resource limits without starting any agents.", "", "Watch a run with swarm top or swarm ui.")
	return nil
}

func (s *setup) preview(o install.Options) {
	if len(s.Selected) == 0 {
		return
	}
	o.Only = s.Selected
	o.DryRun = true
	if !s.json {
		o.Out = s.stdout
	}
	install.Install(context.Background(), o)
}

func (s *setup) worker(name string) doctorHarness {
	for _, h := range s.Doctor.Harnesses {
		if h.Name == name {
			return h
		}
	}
	return doctorHarness{Name: name}
}

func (s *setup) chooseDefaults() {
	if len(s.Selected) > 0 {
		return
	}
	for _, i := range s.Integrations {
		if !i.Available || i.Conflict {
			continue
		}
		if s.worker(i.Harness).Ready || i.Harness == "opencode" || s.Doctor.Scope == "remote" || i.Installed {
			s.Selected = append(s.Selected, i.Harness)
		}
	}
}

func (s *setup) showChecks(o install.Options) {
	d := s.Doctor
	var passed []string
	for _, f := range d.Host {
		if f.Level == "ok" {
			passed = append(passed, f.Name)
		}
	}
	if len(passed) > 0 {
		s.say("\nSystem   ✓ %s", strings.Join(passed, " · "))
	}
	if s.Path.Problem != "" {
		s.say("  ✗ %s", s.Path.Problem)
	}
	for _, f := range d.Host {
		if f.Level == "fail" {
			s.say("  ✗ %s  %s", f.Name, f.Detail)
		}
	}
	if d.Server.Level == "fail" {
		s.say("  ✗ server  %s", d.Server.Detail)
	}
	s.say("Workers  %s", d.Summary)
	if d.Worker != nil && d.Worker.Problem != "" && d.Worker.Problem != deferredPlacement && d.Worker.Problem != d.Summary {
		s.say("  %s", d.Worker.Problem)
	}
	s.say("\nAssistants")
	for _, i := range s.Integrations {
		h := s.worker(i.Harness)
		if !i.Detected && !h.Installed && !slices.Contains(s.Selected, i.Harness) {
			continue
		}
		mark := " "
		if slices.Contains(s.Selected, i.Harness) {
			mark = "✓"
		}
		detail := h.Detail
		switch {
		case i.Conflict:
			detail = i.Detail
		case !i.Available:
			detail = "CLI not on PATH"
		case i.Harness == "opencode":
			detail = "Lead only"
		case h.Ready:
			detail = "Worker ready"
		case detail == "":
			detail = "Worker unavailable"
		}
		s.say("  [%s] %-9s %s", mark, i.Harness, detail)
	}
	if len(s.Selected) == 0 {
		s.say("  None selected. Choose from %s.", strings.Join(install.Harnesses, ", "))
		return
	}
	var hooks []string
	for _, h := range s.Selected {
		if h != "opencode" && o.WantsHooks(h) {
			hooks = append(hooks, h)
		}
	}
	s.say("\nConnect selected assistants with the Swarm skill and MCP tools.")
	if len(hooks) > 0 {
		s.say("Context hooks: %s", strings.Join(hooks, ", "))
	}
}

const setupMCPVersion = "2025-11-25"
const setupMCPProbe = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + setupMCPVersion + `","capabilities":{},"clientInfo":{"name":"setup","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
`

// Initialize and list tools over the real stdio transport. Neither request
// starts the daemon, spends tokens or reads a project snapshot.
func checkSetupMCP(bin, lead string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "mcp", "--lead-harness", lead)
	cmd.Dir = "/"
	cmd.Stdin = strings.NewReader(setupMCPProbe)
	b, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("MCP startup failed for %s: %w", bin, err)
	}
	return verifySetupMCP(b)
}

func verifySetupMCP(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	tools := make(map[string]bool)
	var initialized, preview bool
	for {
		var resp struct {
			JSONRPC string
			ID      int
			Error   json.RawMessage
			Result  struct {
				ProtocolVersion string
				ServerInfo      struct{ Name string }
				Tools           []struct {
					Name        string
					InputSchema struct {
						Properties map[string]struct{ Type string }
					}
				}
			}
		}
		if err := dec.Decode(&resp); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("invalid MCP response: %w", err)
		}
		if resp.JSONRPC != "2.0" || resp.Error != nil {
			return fmt.Errorf("invalid MCP reply to request %d", resp.ID)
		}
		switch resp.ID {
		case 1:
			initialized = resp.Result.ProtocolVersion == setupMCPVersion && resp.Result.ServerInfo.Name == "swarm"
		case 2:
			for _, tool := range resp.Result.Tools {
				tools[tool.Name] = true
				if tool.Name == "spawn_flow" {
					preview = tool.InputSchema.Properties["preview"].Type == "boolean"
				}
			}
		}
	}
	if !initialized {
		return errors.New("Swarm MCP handshake failed")
	}
	for _, name := range []string{"swarm_status", "spawn_agent", "spawn_flow", "wait_agents", "apply_patch"} {
		if !tools[name] {
			return fmt.Errorf("MCP tool discovery failed: missing %s", name)
		}
	}
	if !preview {
		return errors.New("MCP spawn_flow is missing boolean preview support")
	}
	return nil
}

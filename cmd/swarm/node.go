package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/inference"
	"github.com/vitarb/swarm/internal/install"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/node/supervisor"
	"github.com/vitarb/swarm/internal/runtime"
)

// hidden are the programs swarm runs as itself inside units and sandboxes.
// They are not for people and are left out of the usage text.
var hidden = []command{
	{"_refresh", "refresh an integration during a release upgrade", runRefresh},
	{"_supervise", "run an attempt's job (a unit's main process) DIR", runSupervise},
	{"_finish", "record systemd's verdict (a unit's ExecStopPost) DIR", runFinish},
	{"_fake-harness", "the fake agent CLI for tests", runFakeHarness},
	{"_agy-serve", "serve the AgY keyring service", runAgyServe},
	{"_worker-hook", "emit trusted runtime notices inside a worker sandbox", runWorkerHook},
}

func runNode(c *cli, args []string) int {
	if code, ok := c.parse(c.flags("node"), args); !ok {
		return code
	}
	log := slog.New(slog.NewTextHandler(c.stderr, nil))
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	state := config.StateDir(c.env)
	if state == "" {
		fmt.Fprintln(c.stderr, "swarm: no state directory: set HOME, XDG_STATE_HOME or SWARM_STATE_DIR")
		return exitError
	}
	token, err := readNodeToken(cfg, c.env)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("swarm node starting", "server", cfg.Client.Server, "state", state, "version", version)
	up := &updater{server: cfg.Client.Server, token: token, getenv: c.env, log: log}
	err = node.Run(ctx, node.Options{
		Server: cfg.Client.Server, Token: token, Dir: filepath.Join(state, "node"),
		Config: cfg.NodeConfig(), Getenv: c.env, Version: version, Log: log, Update: up.update,
	})
	if errors.Is(err, node.ErrUpdated) {
		err = up.restart()
		fmt.Fprintf(c.stderr, "swarm: the node was updated but could not restart (%v); start `%s node` again\n", err, config.AppName)
		return exitError
	}
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	return exitOK
}

// nodeTokenFile returns where a standalone worker keeps its scoped per-node
// token. An explicit non-empty [client] token_file overrides it; otherwise
// workers use <state>/node-token so joining never overwrites an operator or
// local server's <state>/token.
func nodeTokenFile(cfg *config.Config, env func(string) string) string {
	if cfg.Client.TokenFile != "" {
		return cfg.TokenFile()
	}
	state := config.StateDir(env)
	if state == "" {
		return ""
	}
	return filepath.Join(state, "node-token")
}

// readNodeToken prefers the dedicated worker token file when present and falls
// back to cfg.TokenFile() for legacy shared-token nodes.
func readNodeToken(cfg *config.Config, env func(string) string) (string, error) {
	nf := nodeTokenFile(cfg, env)
	if nf != "" && nf != cfg.TokenFile() {
		if _, err := os.Stat(nf); err == nil {
			return readToken(nf)
		}
	}
	return readToken(cfg.TokenFile())
}

// readToken reads the shared token a node needs: the server creates the
// file, and another machine is given a copy.
func readToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no token at %s: copy the server's token file there, or set [client] token_file", path)
	}
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(data))
	if t == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return t, nil
}

// startNode runs this machine's node inside `swarm server` (see serve). It
// shares the server's object store and talks to it over loopback HTTP like
// any other node. The returned function waits for it to stop.
func startNode(ctx context.Context, log *slog.Logger, o node.Options) func() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := node.Run(ctx, o); err != nil {
			log.Error("the node stopped", "err", err)
		}
	}()
	return func() { <-done }
}

func dirArg(c *cli, name string, args []string) (spool.Dir, bool) {
	if len(args) != 1 {
		fmt.Fprintf(c.stderr, "usage: swarm %s <attempt dir>\n", name)
		return "", false
	}
	return spool.Dir(args[0]), true
}

func runSupervise(c *cli, args []string) int {
	dir, ok := dirArg(c, "_supervise", args)
	if !ok {
		return exitUsage
	}
	return supervisor.Supervise(context.Background(), dir)
}

func runFinish(c *cli, args []string) int {
	dir, ok := dirArg(c, "_finish", args)
	if !ok {
		return exitUsage
	}
	return supervisor.Finish(dir, c.env)
}

func runFakeHarness(c *cli, args []string) int {
	return harness.RunFake(os.Stdin, c.stdout, c.stderr)
}

func runAgyServe(c *cli, args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := harness.ServeAgyAuth(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintln(c.stderr, "swarm _agy-serve:", err)
		return exitError
	}
	return exitOK
}

type doctorReport struct {
	Scope     string            `json:"scope"`
	Readiness string            `json:"readiness"`
	Summary   string            `json:"summary"`
	OK        bool              `json:"ok"`
	Server    doctorFinding     `json:"server"`
	Host      []doctorFinding   `json:"host"`
	Harnesses []doctorHarness   `json:"harnesses"`
	Worker    *api.WorkerChoice `json:"worker,omitempty"`
	Placement string            `json:"placement,omitempty"`
}

type doctorFinding struct {
	Level   runtime.Level `json:"level"`
	Name    string        `json:"name"`
	Detail  string        `json:"detail"`
	Package string        `json:"package,omitempty"`
}

const doctorLevelAbsent runtime.Level = "absent"

type doctorHarness struct {
	Name      string        `json:"name"`
	Level     runtime.Level `json:"level"`
	Installed bool          `json:"installed"`
	Ready     bool          `json:"ready"`
	Version   string        `json:"version,omitempty"`
	Detail    string        `json:"detail,omitempty"`
}

// runDoctor reports whether the configured execution path is usable.
// Strict mode checks local worker requirements even for a remote client.
func runDoctor(c *cli, args []string) int {
	fs := c.flags("doctor")
	asJSON := fs.Bool("json", false, "print the report as JSON on stdout, even when checks fail (exit 1)")
	strict := fs.Bool("strict", false, "also require local worker prerequisites and every installed worker login")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	report, err := buildDoctor(c, *strict)
	if err != nil {
		if *asJSON {
			return doctorReport{Readiness: "blocked", Summary: "Swarm configuration could not be loaded. Run swarm config check."}.write(c, true)
		}
		fmt.Fprintln(c.stderr, "swarm:", err)
		return exitError
	}
	// Only doctor compares registrations against its own executable. Setup
	// inspects them separately using the final path after bootstrapping.
	bin, _ := installBinary()
	for _, d := range install.CheckDrift(install.Options{Getenv: c.env, Home: c.env("HOME"), Binary: bin}) {
		fix := fmt.Sprintf("`swarm install --harness %s` (keep `--no-hooks` if used before), then restart the assistant", d.Harness)
		if d.MCP != "" {
			report.Host = append(report.Host, doctorFinding{Level: runtime.LevelWarn, Name: "mcp:" + d.Harness, Detail: d.MCP + ". Run " + fix})
		} else {
			fix = "`swarm install --skill-only`"
		}
		if d.Skill != "" {
			report.Host = append(report.Host, doctorFinding{Level: runtime.LevelWarn, Name: "skill:" + d.Harness, Detail: d.Skill + ". Run " + fix})
		}
	}
	return report.write(c, *asJSON)
}

func buildDoctor(c *cli, strict bool) (doctorReport, error) {
	cfg, err := config.Load(config.Options{Env: c.env})
	if err != nil {
		return doctorReport{}, err
	}
	ctx := context.Background()
	level, detail := doctorServer(ctx, cfg)
	server := doctorFinding{Level: runtime.Level(level), Name: "server", Detail: detail}
	scope := "local"
	switch {
	case cfg.Client.TokenFile == "" && exists(nodeTokenFile(cfg, c.env)):
		scope = "node"
	case !cfg.Server.Node || !loopbackURL(cfg.Client.Server) && !isOwnServer(cfg.Client.Server, cfg.Server.Listen):
		scope = "remote"
	}
	hostChecks := runtime.CheckHost
	if scope == "remote" && !strict {
		hostChecks = runtime.CheckClient
	}
	report := newDoctorReport(server, hostChecks(ctx))
	report.Scope = scope
	probed := map[string]harness.Status{}
	for name, hc := range cfg.Node.Harness.All() {
		ad, _ := harness.Get(name, c.env)
		st := ad.Probe(ctx, harness.ProbeOptions{Getenv: c.env, Binary: hc.Binary})
		if name == "agy" && st.Installed && (scope != "remote" || strict) {
			if _, err := harness.AgyCredentialTool(ctx, c.env); err != nil {
				st.Ready = false
				st.Detail = err.Error()
			}
		}
		probed[name] = st
		report.addHarness(name, st)
	}
	for _, f := range doctorConfigFindings(cfg, probed) {
		report.Host = append(report.Host, doctorFinding(f))
	}
	for _, d := range inference.DiagnoseContext(ctx, c.env) {
		lvl := runtime.LevelOK
		if d.Warn {
			lvl = runtime.LevelWarn
		}
		report.Host = append(report.Host, doctorFinding{
			Level:  lvl,
			Name:   "context:" + d.Model,
			Detail: d.Detail,
		})
	}
	report.Worker, report.Placement = doctorPlacement(ctx, c, cfg, server.Level == runtime.LevelOK)
	report.assess(strict)
	return report, nil
}

const deferredPlacement = "server not running, selection deferred until first use"

// Preview a new run against the current configuration. Opening a Lead session
// would start a stopped server or restart one running a different version.
func doctorPlacement(ctx context.Context, c *cli, cfg *config.Config, serverOK bool) (*api.WorkerChoice, string) {
	var spec model.RunSpec
	var detail string
	if root := client.RepoRoot(ctx, c.cwd); root != "" {
		var err error
		cfg, err = config.Load(config.Options{Env: c.env, ProjectFile: config.FindProjectFile(root)})
		if err != nil {
			return &api.WorkerChoice{Problem: err.Error()}, ""
		}
		here, err := config.NodeID(cfg.Node.Name)
		if err != nil {
			return &api.WorkerChoice{Problem: err.Error()}, ""
		}
		var why string
		spec, why = cfg.CheckoutSpec(model.Origin{Node: here, Path: root})
		spec.Repo = filepath.Base(root)
		spec.RepoKey = client.DetectRepoKey(ctx, root, here)
		if spec.Workspace.Deps == model.DepsBind {
			why += ", pinned to " + string(here)
		}
		detail = fmt.Sprintf("deps=%s (%s)", spec.Workspace.Deps, why)
	} else {
		spec = cfg.ScratchSpec()
	}
	if !serverOK {
		return &api.WorkerChoice{Problem: "server check failed"}, detail
	}
	if cfg.Client.TokenFile == "" && exists(nodeTokenFile(cfg, c.env)) {
		return &api.WorkerChoice{Problem: "enrolled worker does not hold operator fleet view"}, detail
	}
	token, err := readToken(cfg.TokenFile())
	if err != nil && !loopbackURL(cfg.Client.Server) {
		return &api.WorkerChoice{Problem: "cannot read server token"}, detail
	}
	cl, err := api.New(cfg.Client.Server, token, api.WithTimeout(5*time.Second))
	if err != nil {
		return &api.WorkerChoice{Problem: "invalid server address"}, detail
	}
	worker, err := cl.ResolveWorker(ctx, api.WorkerRequest{Spec: spec, LeadHarness: client.DetectLeadHarness(c.env)})
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) && loopbackURL(cfg.Client.Server) {
			if c.env("SWARM_NO_AUTOSTART") == "1" {
				return &api.WorkerChoice{Problem: "server stopped and automatic start disabled. Run swarm server."}, detail
			}
			choice := &api.WorkerChoice{Problem: deferredPlacement}
			if spec.Defaults.Harness != model.AutoHarness {
				choice.Harness = spec.Defaults.Harness
			}
			return choice, detail
		}
		return &api.WorkerChoice{Problem: err.Error()}, detail
	}
	return worker, detail
}

// doctorConfigFindings warns about node-local alias targets or [node.model.*]
// caps that do not match any model advertised by this machine's harnesses.
func doctorConfigFindings(cfg *config.Config, probed map[string]harness.Status) []runtime.Finding {
	var out []runtime.Finding
	knownAliases := map[string]bool{}
	anyRestricted := false
	for name, hc := range cfg.Node.Harness.All() {
		st := probed[name]
		if len(st.Models) > 0 {
			anyRestricted = true
		}
		for _, alias := range slices.Sorted(maps.Keys(hc.Aliases)) {
			knownAliases[alias] = true
			target := hc.Aliases[alias]
			if len(st.Models) > 0 && !harnessAdvertisesModel(st.Models, target) {
				out = append(out, runtime.Finding{
					Level:  runtime.LevelWarn,
					Name:   "aliases",
					Detail: fmt.Sprintf("node.harness.%s.aliases.%s targets %q, which is not advertised by %s", name, alias, target, name),
				})
			}
		}
	}
	if anyRestricted && len(cfg.Node.Model) > 0 {
		for _, sel := range slices.Sorted(maps.Keys(cfg.Node.Model)) {
			if cfg.Node.Model[sel].MaxConcurrent <= 0 || knownAliases[sel] {
				continue
			}
			matched := false
			for _, st := range probed {
				if len(st.Models) > 0 && harnessAdvertisesModel(st.Models, sel) {
					matched = true
					break
				}
			}
			if !matched {
				out = append(out, runtime.Finding{
					Level:  runtime.LevelWarn,
					Name:   "models",
					Detail: fmt.Sprintf("node.model.%q max_concurrent=%d does not match any advertised local model or alias", sel, cfg.Node.Model[sel].MaxConcurrent),
				})
			}
		}
	}
	return out
}

func harnessAdvertisesModel(models []string, want string) bool {
	if len(models) == 0 {
		return true
	}
	if p, _, ok := strings.Cut(want, "/"); ok {
		return slices.Contains(models, want) || slices.Contains(models, p+"/*")
	}
	return slices.Contains(models, want) || slices.ContainsFunc(models, func(m string) bool {
		return strings.HasSuffix(m, "/"+want)
	})
}

func newDoctorReport(server doctorFinding, host []runtime.Finding) doctorReport {
	report := doctorReport{
		OK:        server.Level != runtime.LevelFail,
		Server:    server,
		Host:      make([]doctorFinding, 0, len(host)),
		Harnesses: []doctorHarness{},
	}
	for _, f := range host {
		report.Host = append(report.Host, doctorFinding(f))
		report.OK = report.OK && f.Level != runtime.LevelFail
	}
	return report
}

func (r *doctorReport) addHarness(name string, st harness.Status) {
	level := runtime.LevelOK
	switch {
	case !st.Installed:
		level = doctorLevelAbsent // An absent harness is optional.
	case !st.Ready:
		level = runtime.LevelWarn
	}
	r.Harnesses = append(r.Harnesses, doctorHarness{
		Name: name, Level: level, Installed: st.Installed, Ready: st.Ready,
		Version: st.Version, Detail: st.Detail,
	})
}

// assess defers judging an unready worker until we know which alternatives
// are usable. Fleet placement takes precedence over local CLI discovery.
func (r *doctorReport) assess(strict bool) {
	choice := r.Worker
	local := r.Scope == "node" || (r.Scope == "local" && choice.Problem == deferredPlacement)
	var ready, bad []string
	for _, h := range r.Harnesses {
		if h.Ready {
			ready = append(ready, h.Name)
		} else if h.Installed {
			bad = append(bad, h.Name)
		}
	}
	for i, h := range r.Harnesses {
		if h.Installed && !h.Ready && (strict || local && (len(ready) == 0 || choice.Harness == h.Name)) {
			r.Harnesses[i].Level = runtime.LevelFail
		}
	}
	status, summary := "ready", ""
	switch {
	case !r.OK:
		status, summary = "blocked", "Resolve the failed server or host checks above."
	case strict && len(bad) > 0:
		status, summary = "action_required", "Fix the installed workers listed above: "+strings.Join(bad, ", ")
	case local && choice.Harness != "" && !slices.Contains(ready, choice.Harness):
		status, summary = "action_required", "Configure the selected "+choice.Harness+" worker or change defaults.harness."
	case local && len(ready) == 0:
		status, summary = "action_required", "Install and sign in to at least one worker CLI."
	case local:
		summary = "Local checks passed for " + strings.Join(ready, ", ") + "."
	case choice.Waiting || choice.Problem == deferredPlacement:
		status, summary = "unverified", "No live worker confirmed. Check swarm nodes."
	case choice.Harness != "" && choice.Problem != "":
		status, summary = "blocked", choice.Problem
	case choice.Harness == "" && len(choice.Eligible) > 0:
		summary = "Choose an available worker or use a configured role."
	case choice.Harness != "" && len(choice.Nodes) > 0:
		summary = choice.Harness + " can run on " + strings.Join(choice.Nodes, ", ") + "."
	default:
		status, summary = "unverified", "Could not resolve a worker. Check swarm nodes and the placement details above."
	}
	r.OK = status == "ready"
	r.Readiness = status
	r.Summary = summary
}

func (r doctorReport) write(c *cli, asJSON bool) int {
	if asJSON {
		if code := c.emit(r); code != exitOK {
			return code
		}
	} else {
		r.writeText(c.stdout)
	}
	if !r.OK {
		return exitError
	}
	return exitOK
}

func (r doctorReport) writeText(w io.Writer) {
	fmt.Fprintln(w, "server:")
	fmt.Fprintf(w, "  %-4s %-10s %s\n", r.Server.Level, r.Server.Name, r.Server.Detail)
	fmt.Fprintln(w, "host:")
	for _, f := range r.Host {
		fmt.Fprintf(w, "  %-4s %-10s %s\n", f.Level, f.Name, f.Detail)
	}
	fmt.Fprintln(w, "harnesses:")
	installed := false
	for _, h := range r.Harnesses {
		installed = installed || h.Installed
		level := h.Level
		if level == doctorLevelAbsent {
			level = "-"
		}
		line := h.Version
		if h.Detail != "" {
			line = strings.TrimSpace(line + " " + h.Detail)
		}
		fmt.Fprintf(w, "  %-4s %-10s %s\n", level, h.Name, line)
	}
	if !installed && r.Scope != "remote" {
		fmt.Fprintln(w, "No agent CLI is installed here: install claude, codex, agy or pi and log in to it, and this machine can run agents.")
	}
	deferred := r.Worker != nil && r.Worker.Problem == deferredPlacement
	if deferred && r.Worker.Harness == "" {
		fmt.Fprintln(w, "default worker: selected on first use")
	} else {
		printWorkerChoice(w, r.Worker)
	}
	if r.Placement != "" {
		fmt.Fprintln(w, "placement:", r.Placement)
	}
	if !deferred && r.Worker != nil && r.Worker.Harness != "" {
		names := strings.Join(r.Worker.Nodes, ", ")
		if names == "" {
			names = "none"
		}
		fmt.Fprintf(w, "eligible nodes for %s: %s\n", r.Worker.Harness, names)
	}
	if r.Readiness != "" {
		fmt.Fprintf(w, "worker readiness (%s): %s  %s\n", r.Scope, strings.ReplaceAll(r.Readiness, "_", " "), r.Summary)
	}
}

// doctorServer says whether the server [client] server names answers. A
// local server that is not running is fine: the first call starts it.
func doctorServer(ctx context.Context, cfg *config.Config) (level, detail string) {
	addr := cfg.Client.Server
	local := loopbackURL(addr)
	probe, err := api.New(addr, "", api.WithTimeout(5*time.Second))
	if err != nil {
		return "fail", err.Error()
	}
	h, err := probe.Health(ctx)
	switch {
	case err != nil && local && errors.Is(err, syscall.ECONNREFUSED):
		return "ok", "not running (starts on first use)"
	case err != nil && local:
		return "fail", fmt.Sprintf("%s does not answer: %v", addr, err)
	case err != nil:
		return "fail", fmt.Sprintf("%s, on another machine, does not answer: %v; check that its server runs and listens there", addr, err)
	case h.Protocol != api.ProtocolVersion && local:
		return "fail", fmt.Sprintf("running at %s, version %s (protocol %d), which this binary (protocol %d) cannot use; "+
			"the next call restarts it with this version", addr, h.Version, h.Protocol, api.ProtocolVersion)
	case h.Protocol != api.ProtocolVersion:
		return "fail", fmt.Sprintf("%s, on another machine, is version %s (protocol %d) and this binary speaks protocol %d; "+
			"fetch the server's binary again (`%s nodes add` there prints how)", addr, h.Version, h.Protocol, api.ProtocolVersion, config.AppName)
	case local:
		return "ok", fmt.Sprintf("running at %s, version %s", addr, h.Version)
	}
	return "ok", fmt.Sprintf("%s, on another machine, answers: version %s", addr, h.Version)
}

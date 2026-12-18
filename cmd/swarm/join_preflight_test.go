package main

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

func TestNodeJoinPreflightHostCheckAndPriority(t *testing.T) {
	r := newJoinRig(t)
	previousServerProbe = func(context.Context, *config.Config, func(string) string, model.NodeID, bool) (func() error, error) {
		return nil, nil
	}
	stopLocalServer = func(context.Context, *config.Config, func(string) string) (bool, error) {
		return false, nil
	}
	srvURL, srvTok := testServer(t)
	lead, err := api.New(srvURL, srvTok)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Failing CheckHost aborts BEFORE consuming a single-use ticket or
	//    writing credentials/config.
	tr, err := lead.CreateJoinTicket(t.Context(), api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	checkHost = func(context.Context) []runtime.Finding {
		return []runtime.Finding{
			{Level: runtime.LevelOK, Name: "os", Detail: "Linux"},
			{Level: runtime.LevelFail, Name: "bwrap", Detail: "missing (install package: bubblewrap)"},
			{Level: runtime.LevelFail, Name: "pasta", Detail: "missing: required for worker networking (install package: passt)"},
		}
	}
	mFail := newMachine(t, r.stubs)
	code, out := mFail.sh("node", "join", srvURL, "--ticket", tr.Ticket, "--no-service")
	if code != exitError {
		t.Fatalf("expected failure on broken host, got exit %d:\n%s", code, out)
	}
	for _, want := range []string{"failed required host checks", "bubblewrap", "passt", "ticket was not used"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if exists(mFail.nodeToken()) || exists(mFail.conf()) {
		t.Fatalf("failed preflight mutated disk: token=%v conf=%v", exists(mFail.nodeToken()), exists(mFail.conf()))
	}

	// 2. After fixing host prerequisites (leaving a non-blocking DNS warning),
	//    the SAME single-use ticket still works and --priority writes [node] priority.
	checkHost = func(context.Context) []runtime.Finding {
		return []runtime.Finding{
			{Level: runtime.LevelOK, Name: "bwrap", Detail: "/usr/bin/bwrap"},
			{Level: runtime.LevelWarn, Name: "dns", Detail: "loopback only"},
		}
	}
	code, out = mFail.sh("node", "join", srvURL, "--ticket", tr.Ticket, "--name", "burst1", "--priority", "-10", "--no-service")
	if code != exitOK {
		t.Fatalf("retry after fixing host checks failed (exit %d):\n%s", code, out)
	}
	if !strings.Contains(out, "warning: dns: loopback only") {
		t.Errorf("expected DNS warning in output:\n%s", out)
	}
	loaded, err := config.Load(config.Options{Env: mFail.env})
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Node.Name != "burst1" || loaded.Node.Priority != -10 {
		t.Fatalf("loaded node config = name:%q priority:%d", loaded.Node.Name, loaded.Node.Priority)
	}

	// 3. SSH push forwards --priority to remote `node join`.
	var cmds []string
	sshExec = func(_ context.Context, _ string, cmd string, _ io.Reader, stdout, _ io.Writer) error {
		cmds = append(cmds, cmd)
		if cmd == "uname -s -m" {
			_, _ = io.WriteString(stdout, "Linux x86_64\n")
		}
		return nil
	}
	mLead := newMachine(t, r.stubs)
	mLead.file(mLead.conf(), "[client]\nserver = \""+srvURL+"\"\n")
	mLead.file(mLead.token(), srvTok+"\n")
	code, out = mLead.sh("nodes", "add", "gpu-box", "--url", srvURL, "--name", "gpu1", "--max-tasks", "2", "--priority", "5")
	if code != exitOK {
		t.Fatalf("nodes add --priority failed (exit %d):\n%s", code, out)
	}
	// The scripts travel base64-encoded, so check the decoded join script.
	inner := decodeShBootstrap(t, cmds[len(cmds)-1])
	if !strings.Contains(inner, "--priority 5") || !strings.Contains(inner, "--max-tasks 2") {
		t.Fatalf("SSH join command missing flags (inner %q):\n%s", inner, strings.Join(cmds, "\n"))
	}
}

func TestDoctorConfigAliasAndModelLimitWarnings(t *testing.T) {
	cfg := &config.Config{
		Node: config.Node{
			Harness: config.ByHarness[config.NodeHarness]{
				Pi: config.NodeHarness{
					Aliases: map[string]string{
						"qwen4": "qwen4-local/qwen4-35b-mxfp8",
						"typo":  "qwen4-local/does-not-exist",
					},
				},
			},
			Model: map[string]config.ModelLimit{
				"qwen4":                  {MaxConcurrent: 4}, // matches alias
				"deepseek-local/missing": {MaxConcurrent: 1}, // unmatched
			},
		},
	}
	probed := map[string]harness.Status{
		"pi": {
			Installed: true, Ready: true,
			Models: []string{"qwen4-local/qwen4-35b-mxfp8"},
		},
	}
	findings := doctorConfigFindings(cfg, probed)
	if len(findings) != 2 {
		t.Fatalf("expected 2 warnings, got %+v", findings)
	}
	if findings[0].Name != "aliases" || !strings.Contains(findings[0].Detail, "does-not-exist") {
		t.Errorf("unexpected alias warning: %+v", findings[0])
	}
	if findings[1].Name != "models" || !strings.Contains(findings[1].Detail, "deepseek-local/missing") {
		t.Errorf("unexpected model limit warning: %+v", findings[1])
	}
}

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/scrub"
	"github.com/vitarb/swarm/internal/stream"
)

// turns keeps the participant identity and transport alive. Each prompt is
// the complete, committed context. A rejected turn must never enter history.
type turnWorker struct {
	id, model, effort string
	adapter           harness.Adapter
	env               func(string) string
}

type turnInput struct {
	Window    *int   `json:"window"`
	Prompt    string `json:"prompt"`
	TimeoutMS int    `json:"timeout_ms"`
}

type turnOutput struct {
	ID      string           `json:"id"`
	Window  int              `json:"window"`
	Status  string           `json:"status"`
	Text    string           `json:"text"`
	Error   string           `json:"error,omitempty"`
	Calls   int              `json:"calls"`
	Usage   map[string]int64 `json:"usage"`
	Partial bool             `json:"partial"`
}

func runTurns(c *cli, args []string) int {
	var worker turnWorker
	fs := c.flags("turns")
	name := fs.String("harness", "", "pi or agy")
	fs.StringVar(&worker.model, "model", "", "concrete harness model")
	fs.StringVar(&worker.id, "id", "", "participant ID")
	fs.StringVar(&worker.effort, "effort", "", "harness reasoning effort")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	if (*name != "agy" && *name != "pi") || worker.model == "" || worker.id == "" {
		fs.Usage()
		return exitUsage
	}
	worker.adapter, _ = harness.Get(*name, c.env)
	worker.env = c.env
	scanner := bufio.NewScanner(c.in())
	scanner.Buffer(nil, 1<<20)
	encoder := json.NewEncoder(c.stdout)
	for scanner.Scan() {
		var req turnInput
		err := json.Unmarshal(scanner.Bytes(), &req)
		out := turnOutput{ID: worker.id, Usage: map[string]int64{}}
		if req.Window != nil {
			out.Window = *req.Window
		}
		if err != nil || req.Window == nil || req.TimeoutMS <= 0 || req.TimeoutMS > 3600000 || strings.TrimSpace(req.Prompt) == "" {
			out.Status, out.Error = "invalid", "expected window, prompt and timeout_ms in 1..3600000"
		} else {
			worker.run(req, &out)
		}
		if encoder.Encode(out) != nil {
			return exitError
		}
	}
	if scanner.Err() != nil {
		fmt.Fprintln(c.stderr, "swarm turns: cannot read JSONL request (maximum 1 MiB)")
		return exitError
	}
	return exitOK
}

func (w turnWorker) run(req turnInput, out *turnOutput) {
	out.Status, out.Error, out.Partial = "error", "cannot create private directory", true
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	root, err := os.MkdirTemp("", "swarm-turn-*")
	if err != nil {
		return
	}
	defer os.RemoveAll(root)
	home, workspace := filepath.Join(root, "home"), filepath.Join(root, "workspace")
	prompt := filepath.Join(root, "prompt")
	if os.Mkdir(home, 0700) != nil || os.Mkdir(workspace, 0700) != nil || os.WriteFile(prompt, []byte(req.Prompt), 0600) != nil {
		return
	}
	plan, err := w.adapter.Prepare(ctx, harness.Request{
		Getenv: w.env, SingleTurn: true, Model: w.model, Effort: w.effort,
		Prompt: prompt, Dir: root, Home: home, Timeout: timeout,
	})
	if err != nil {
		out.Error = "harness setup failed (check model, CLI and login)"
		return
	}
	// Players need their provider endpoint, including loopback for local
	// inference. No checkout, inbox or agent socket is bound.
	sb := runtime.Sandbox{
		HostNet: true, Home: home, Workspace: workspace, ReadOnlyWorkspace: true,
		Argv: plan.Argv, Env: plan.Env,
	}
	for _, b := range plan.Binds {
		sb.Binds = append(sb.Binds, runtime.Bind(b))
	}
	cmd, err := sb.Command(ctx)
	if err != nil {
		out.Error = "sandbox setup failed"
		return
	}
	if plan.Stdin != "" {
		in, err := os.Open(plan.Stdin)
		if err != nil {
			out.Error = "input setup failed"
			return
		}
		defer in.Close()
		cmd.Stdin = in
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error { return runtime.KillProcessGroup(cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 250 * time.Millisecond
	executeTurn(ctx, cmd, w.adapter.Driver(), out)
	var sc scrub.Scrubber
	for _, value := range plan.Secrets {
		sc.Register(value, "secret")
	}
	out.Text = sc.Scrub(out.Text)
}

// Only return the final response. Harness diagnostics, reasoning, tools and
// raw session records do not belong on the caller's channel.
func executeTurn(ctx context.Context, cmd *exec.Cmd, driver stream.Driver, out *turnOutput) {
	out.Status, out.Error, out.Partial = "error", "harness start failed", true
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	if err := cmd.Start(); err != nil {
		return
	}
	const limit = 8 << 20
	lr := &io.LimitedReader{R: stdout, N: limit}
	sc := bufio.NewScanner(lr)
	sc.Buffer(make([]byte, 64<<10), limit)
	var usage stream.Usage
	var answer string
	var finished, failed bool
	var violation string
	diagnostic := "harness failed"
	for sc.Scan() {
		for _, ev := range driver.Parse(sc.Bytes()) {
			// AgY can resend the same completed step with corrected usage.
			// The driver marks such corrections KindUsage. Count completed
			// assistant responses independently of the presence of metering.
			if ev.RawType == "message_end" || (ev.Kind == stream.KindThinking && ev.RawType == "step_update:agent_response:done") {
				out.Calls++
			}
			if ev.UsageDelta && out.Calls > 1 {
				usage.Add(ev.Usage)
			} else {
				usage.Merge(ev.Usage)
			}
			switch ev.Kind {
			case stream.KindToolStart, stream.KindToolEnd:
				violation = "tool activity"
			case stream.KindResult:
				finished, answer = true, ev.Text
			}
			if ev.IsError {
				failed = true
				if strings.Contains(ev.Text, "invalid model selection") {
					diagnostic = "invalid model selection (check the model and effort combination)"
				}
			}
		}
		if out.Calls > 1 {
			violation = "multiple responses"
		}
		if violation != "" {
			break
		}
	}
	if sc.Err() != nil || lr.N == 0 {
		violation = "output limit"
	}
	if violation != "" {
		_ = cmd.Cancel()
	}
	err = cmd.Wait()
	out.Usage = map[string]int64{
		"input_tokens": usage.InputTokens.N, "output_tokens": usage.OutputTokens.N,
		"cache_read_tokens": usage.CacheReadTokens.N, "cache_write_tokens": usage.CacheWriteTokens.N,
	}
	if usage.ReasoningTokens.Set {
		out.Usage["reasoning_tokens"] = usage.ReasoningTokens.N
	}
	switch {
	case ctx.Err() != nil:
		out.Status, out.Error = "late", "deadline elapsed"
	case violation != "":
		out.Status, out.Error = "invalid", violation
	case err != nil || failed:
		out.Error = diagnostic
	case !finished || out.Calls != 1 || strings.TrimSpace(answer) == "":
		out.Status, out.Error = "invalid", "expected one complete response"
	default:
		out.Status, out.Error, out.Text = "ok", "", answer
		out.Partial = !usage.InputTokens.Set || !usage.OutputTokens.Set
	}
}

package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

// Background cadences of the live monitor: the run long-poll holds open for
// runWait, nodes and the run list refresh on their own slow ticks, and logs
// are tailed once per second by default.
const (
	runWait            = 5 * time.Second        // long-poll wait the run watch asks for
	watchBackoff       = 500 * time.Millisecond // brief pause after a transient failure
	nodesInterval      = 1500 * time.Millisecond
	runsInterval       = 2 * time.Second
	DefaultLogInterval = 1 * time.Second
	apiTimeout         = 3 * time.Second // bound on non-long-poll calls
	logTailDuration    = 1500 * time.Millisecond
)

// Config drives the live Run loop.
type Config struct {
	API       *api.Client
	LocalNode string        // configured node name on this machine
	RunID     string        // optional: open a specific run until the user navigates
	Session   string        // optional: filter Runs() by session
	Interval  time.Duration // log tail interval, defaults to one second
	Options   Options
	Out       io.Writer // defaults to os.Stdout
	In        *os.File  // optional TTY stdin for keyboard controls
}

// Run starts the live terminal monitor and blocks until quit or ctx cancellation.
//
// The main goroutine only reads input and renders: decoded keys, SIGWINCH,
// immediate re-render requests from the background goroutines and a 1s clock
// tick. Background goroutines watch the active run with a long poll, refresh
// nodes and the run list, and tail agent logs; they share the runner state
// under its mutex, and every goroutine exits when runCtx is cancelled.
func Run(ctx context.Context, cfg Config) error {
	if cfg.API == nil {
		return fmt.Errorf("tui: nil api client")
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}

	outFile, _ := cfg.Out.(*os.File)
	ttyOut := isTerminal(outFile)

	runCtx, cancelRun := context.WithCancel(ctx)

	// Enter alt-screen and hide cursor on real terminals, and ensure terminal
	// state is restored promptly on exit before waiting for network goroutines.
	var restoreRaw func()
	var rawActive bool
	termActive := false
	enterTerm := func() {
		if ttyOut && !termActive {
			_, _ = io.WriteString(cfg.Out, "\x1b[?1049h\x1b[?25l\x1b[2J\x1b[H")
			termActive = true
		}
	}
	restoreTerm := func() {
		if restoreRaw != nil {
			restoreRaw()
			restoreRaw = nil
		}
		if termActive {
			_, _ = io.WriteString(cfg.Out, "\x1b[?25h\x1b[?1049l")
			termActive = false
		}
	}
	enterTerm()

	keyCh := make(chan key, 16)
	updates := make(chan struct{}, 1)
	var wg sync.WaitGroup

	in := cfg.In
	cfg.In = nil // A noninteractive monitor must never wait for a selection.
	if ttyOut && isTerminal(in) {
		if restore, ok := enableRaw(int(in.Fd())); ok {
			restoreRaw = restore
			rawActive = true
			cfg.In = in
			wg.Go(func() { readKeys(runCtx, int(in.Fd()), keyCh) })
		}
	}
	defer func() {
		cancelRun()
		restoreTerm()
		wg.Wait()
	}()

	// Keep exit signals separate from SIGWINCH so rapid resize bursts never
	// fill the channel and drop SIGINT/SIGTERM/SIGHUP.
	exitCh := make(chan os.Signal, 2)
	signal.Notify(exitCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(exitCh)

	winchCh := make(chan os.Signal, 1)
	signal.Notify(winchCh, syscall.SIGWINCH)
	defer signal.Stop(winchCh)

	var tstpCh chan os.Signal
	if ttyOut {
		tstpCh = make(chan os.Signal, 1)
		signal.Notify(tstpCh, syscall.SIGTSTP)
		defer signal.Stop(tstpCh)
	}

	state := newRunner(cfg)
	wg.Go(func() { state.watchRuns(runCtx, updates) })
	wg.Go(func() { state.pollRuns(runCtx, updates) })
	if !cfg.Options.PanesOnly {
		wg.Go(func() { state.pollNodes(runCtx, updates) })
	}
	wg.Go(func() { state.tailLogs(runCtx, updates) })

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var screen screen
	var preview previewLoader
	var title titleLoader
	var summary summaryLoader
	for {
		w, h := 120, 40
		if ttyOut {
			w, h = termSize(int(outFile.Fd()))
		}
		state.resize(w, h)
		snap := state.snapshot(time.Now())
		l := snap.layout(cfg.Options, w, h)
		preview.update(runCtx, &wg, cfg.API, &snap, l)
		title.update(snap, cfg.Options, l)
		summary.update(snap, cfg.Options)
		if err := screen.write(cfg.Out, renderFrame(snap, cfg.Options, l, w), w, h, ttyOut); err != nil {
			return err
		}
		select {
		case <-runCtx.Done():
			return nil
		case <-exitCh:
			return nil
		case <-winchCh:
		case <-tstpCh:
			restoreTerm()
			contCh := make(chan os.Signal, 1)
			signal.Notify(contCh, syscall.SIGCONT)
			signal.Reset(syscall.SIGTSTP)
			_ = syscall.Kill(os.Getpid(), syscall.SIGTSTP)
			select {
			case <-contCh:
				signal.Stop(contCh)
				signal.Notify(tstpCh, syscall.SIGTSTP)
				enterTerm()
				if rawActive && isTerminal(in) {
					if restore, ok := enableRaw(int(in.Fd())); ok {
						restoreRaw = restore
					}
				}
				screen.frame, screen.w, screen.h = "", 0, 0
			case <-exitCh:
				signal.Stop(contCh)
				return nil
			case <-runCtx.Done():
				signal.Stop(contCh)
				return nil
			}
		case k := <-keyCh:
			if state.handleKey(k, snap, w, h) {
				return nil
			}
		case <-title.due:
			title.due = nil
			if title.settled && !title.retried {
				// Allow a single retry after the server's offer cooldown,
				// including time for the first request to reach it.
				title.retried = true
				title.due = time.After(api.TitleInterval + api.TitleBudget)
			}
			id := title.id
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(runCtx, apiTimeout)
				defer cancel()
				// The run watch delivers the reply, if any. Errors here
				// (including older servers) never hide real progress.
				_ = cfg.API.RequestTitle(ctx, model.RunID(id))
			})
		case <-summary.due:
			id := summary.request()
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(runCtx, apiTimeout)
				defer cancel()
				_ = cfg.API.RequestSummary(ctx, id)
			})
		case a := <-preview.done:
			preview.finish(a, time.Now())
		case <-updates:
		case <-ticker.C:
		}
	}
}

// Wait for a stable selection and group of agents. One request on entry,
// then another opportunity when work settles and may have freed a model.
// The server coalesces requests across terminals and caches accepted titles.
type titleLoader struct {
	id      string
	agents  int
	settled bool
	retried bool
	due     <-chan time.Time
}

func (t *titleLoader) update(s Snapshot, opts Options, l layout) {
	p := s.Page
	if opts.Scrub || opts.PanesOnly || s.ErrText != "" || s.Help || s.Fleet || s.history.open || s.history.evidence ||
		(!s.Picking && !l.brief) || p == nil || p.Run.Generated != nil || len(p.Agents) < 2 ||
		(s.Picking && p.Run.ID != s.PickerID) || p.Run.Title != "" && p.Run.Title != p.Agents[0].Title {
		*t = titleLoader{}
		return
	}
	settled := !slices.ContainsFunc(p.Agents, IsActive)
	if t.id == p.Run.ID && t.agents == len(p.Agents) && t.settled == settled {
		return
	}
	*t = titleLoader{id: p.Run.ID, agents: len(p.Agents), settled: settled}
	if slices.ContainsFunc(p.Agents[1:], func(r ui.Row) bool { return r.Title != "" && r.Title != p.Agents[0].Title }) {
		t.due = time.After(500 * time.Millisecond)
	}
}

// Check output can switch from live bytes to a final capture with the
// same attempt ID. Include the read mode in both request and cache identity.
type previewMode uint8

const (
	previewText previewMode = iota
	previewCheck
	previewLiveCheck
	previewFailedLog
)

func (s Snapshot) previewTarget(l layout) (string, previewMode) {
	var row ui.Row
	switch {
	case s.Picking || s.Help || s.Fleet || s.ShowFault:
		return "", previewText
	case s.history.open:
		if !s.history.evidence && !s.history.canPreview(l.body) {
			return "", previewText
		}
		// The list and the opened source must read the same artifact end.
		s.history.evidence = true
		row = s.evidenceRow()
	case l.index >= 0 && len(l.page.tiles) == 0:
		row = s.Page.Agents[l.index]
	default:
		return "", previewText
	}
	view, digest, i := inspectorView(s, row)
	if l.scrub && view == client.ViewPrompt {
		return "", previewText
	}
	switch view {
	case client.ViewChecks:
		if i >= 0 && i < len(row.Checks) {
			c := row.Checks[i]
			if c.Log == "" && !c.Lost && !model.TaskState(c.State).Terminal() {
				return digest, previewLiveCheck
			}
		}
		return digest, previewCheck
	case client.ViewLog:
		if digest != "" && i >= 0 && isFailedState(row.Attempts[i].Outcome) {
			return digest, previewFailedLog
		}
	}
	return digest, previewText
}

// At most one preview is requested by the current screen. Switching away
// abandons its channel and cancels the HTTP request.
type previewLoader struct {
	digest string
	mode   previewMode
	cancel context.CancelFunc
	done   <-chan *artifact
	cached *artifact
	retry  time.Time
}

func (p *previewLoader) finish(a *artifact, now time.Time) {
	p.cached, p.done, p.retry = a, nil, time.Time{}
	switch {
	case a.err != nil || a.mode == previewFailedLog && a.log.needsStderr():
		p.retry = now.Add(runWait)
	case a.mode == previewLiveCheck:
		p.retry = now.Add(DefaultLogInterval)
	}
}

func (p *previewLoader) update(ctx context.Context, wg *sync.WaitGroup, c *api.Client, s *Snapshot, l layout) {
	digest, mode := s.previewTarget(l)
	if digest != p.digest || mode != p.mode {
		if p.cancel != nil {
			p.cancel()
		}
		p.digest, p.mode = digest, mode
		p.done = nil
	}
	if digest == "" {
		return
	}
	a := artifact{digest: digest, mode: mode}
	if p.cached != nil && p.cached.digest == digest && p.cached.mode == mode {
		s.Artifact = p.cached
		if p.retry.IsZero() || s.Now.Before(p.retry) {
			return
		}
		a.log = p.cached.log
	}
	if p.done != nil {
		return
	}
	ch := make(chan *artifact, 1)
	req, cancel := context.WithTimeout(ctx, apiTimeout)
	p.cancel, p.done = cancel, ch
	wg.Go(func() {
		defer cancel()
		ch <- a.fetch(req, c)
	})
}

// notify asks the main loop to re-render, dropping the request if one is
// already queued.
func notify(updates chan<- struct{}) {
	select {
	case updates <- struct{}{}:
	default:
	}
}

// Only the first successful list may choose between opening Runs and
// following a single job. After that, even an empty refresh keeps the choice.
type runChoice uint8

const (
	followRun runChoice = iota
	chooseOnStart
	browseRuns
	fixedRun
)

// runner holds the monitor state shared between the main render loop and the
// background pollers. Every field is guarded by mu.
type runner struct {
	mu             sync.Mutex
	cfg            Config
	runs           []api.RunSummary
	activeID       string
	choice         runChoice
	page           *ui.Page
	index          *pageIndex
	browser        agentBrowser
	jumpKey        key
	jumpSource     string
	jumpTarget     string
	hosts          hostScope
	knownNodes     []string
	nodes          []api.NodeView
	nodesStale     bool
	nodesOn        bool
	nodesWake      chan struct{}
	streams        map[string]*AgentStream
	recentStreams  []string
	width, height  int
	logsWake       chan struct{}
	sel            selection
	history        historySelection
	progressLog    bool
	hideSidebar    bool
	help           bool
	fleet          bool
	fleetID        string
	pickerID       string
	pickerSort     runSort
	pickerOpenOnly bool
	pickerRepo     api.RepoIdentity
	helpScroll     int
	runsWake       chan struct{}
	runsErr        string
	errText        string
	runGen         uint64             // bumped on every run switch; stale tails drop out
	watchCancel    context.CancelFunc // cancels the in-flight run long poll
}

func newRunner(cfg Config) *runner {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultLogInterval
	}
	choice := followRun
	if cfg.RunID != "" {
		choice = fixedRun
	} else if cfg.In != nil && !cfg.Options.PanesOnly {
		choice = chooseOnStart
	}
	return &runner{
		cfg: cfg, width: 120, height: 40,
		runsWake:  make(chan struct{}, 1),
		nodesWake: make(chan struct{}, 1),
		activeID:  cfg.RunID,
		choice:    choice,
		streams:   map[string]*AgentStream{},
		logsWake:  make(chan struct{}, 1),
	}
}

// The picker borrows the same single watch as the open run. Enter can
// reuse the highlighted page without a blank frame or a second request.
func (r *runner) watchID() string {
	if r.choice == browseRuns {
		return r.pickerID
	}
	return r.activeID
}

func (r *runner) switchRunLocked(id string) {
	if id == r.watchID() {
		return
	}
	cancel := r.watchCancel
	if r.choice == browseRuns {
		r.pickerID = id
	} else {
		r.activeID = id
		r.fleet, r.fleetID = false, ""
	}
	r.runGen++
	r.page, r.index = nil, nil
	r.browser, r.jumpKey = agentBrowser{}, 0
	r.hosts = nil
	r.hideSidebar = false
	r.progressLog = false
	r.history = historySelection{}
	r.errText = ""
	r.sel = selection{}
	r.streams = map[string]*AgentStream{}
	r.recentStreams = nil
	notify(r.logsWake)
	if cancel != nil {
		cancel()
	}
}

func (r *runner) setRunsErr(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runsErr = msg
}

// watchRuns waits for each selected run. A switch cancels both the long poll
// and any backoff, even when the next selection has the same ID.
func (r *runner) watchRuns(ctx context.Context, updates chan<- struct{}) {
	for ctx.Err() == nil {
		r.mu.Lock()
		id, preview := r.watchID(), r.choice == browseRuns
		wctx, cancel := context.WithCancel(ctx)
		r.watchCancel = cancel
		r.mu.Unlock()
		if id == "" {
			<-wctx.Done()
		} else if preview {
			// Passing over a row while scrolling should cost no requests.
			select {
			case <-wctx.Done():
			case <-time.After(120 * time.Millisecond):
				r.watchOneRun(wctx, model.RunID(id), updates)
			}
		} else {
			r.watchOneRun(wctx, model.RunID(id), updates)
		}
		cancel()
	}
}

func (r *runner) watchOneRun(ctx context.Context, id model.RunID, updates chan<- struct{}) {
	var after uint64
	for ctx.Err() == nil {
		start := time.Now()
		var page ui.Page
		err := r.cfg.API.Monitor(ctx, id, after, runWait, &page)
		var index *pageIndex
		if err == nil {
			index = indexPage(&page)
		}
		r.mu.Lock()
		if ctx.Err() != nil || r.watchID() != string(id) {
			r.mu.Unlock()
			return
		}
		backoff := err != nil
		if err != nil {
			r.errText = fmt.Sprintf("run %s: %v", id, err)
		} else {
			// A restart can reset the server's version counter.
			backoff = page.Version == after && time.Since(start) < watchBackoff
			if r.page == nil || after != page.Version {
				notify(r.logsWake)
			}
			after = page.Version
			r.rememberPlacements(page.PlacementNodes)
			if r.sel.fault && page.Run.Fault == "" {
				r.sel = selection{}
			}
			r.page, r.index, r.errText = &page, index, ""
		}
		r.mu.Unlock()
		notify(updates)
		if backoff {
			select {
			case <-time.After(watchBackoff):
			case <-ctx.Done():
				return
			}
		}
	}
}

// Only Runs and live placements need telemetry. Wake on the first visible
// frame instead of waiting for the next polling interval.
func (r *runner) pollNodes(ctx context.Context, updates chan<- struct{}) {
	var tick <-chan time.Time
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-tick:
		case <-r.nodesWake:
		}
		r.mu.Lock()
		needed := r.nodesOn
		r.mu.Unlock()
		tick = nil
		if needed {
			r.refreshNodes(ctx, updates)
			tick = time.After(nodesInterval)
		}
	}
}

func (r *runner) refreshNodes(ctx context.Context, updates chan<- struct{}) {
	pctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	nodes, err := r.cfg.API.Nodes(pctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.nodesOn {
		return
	}
	r.nodesStale = err != nil
	if err == nil {
		r.nodes = nodes
		if r.cfg.Options.Scrub {
			for _, n := range nodes {
				r.rememberNode(n.ID)
			}
		}
	}
	notify(updates)
}

// Poll the picker while open and refresh immediately on user request.
// Live views otherwise use only the selected run's long poll.
func (r *runner) pollRuns(ctx context.Context, updates chan<- struct{}) {
	t := time.NewTicker(runsInterval)
	defer t.Stop()
	force := true
	for ctx.Err() == nil {
		r.refreshRuns(ctx, updates, force)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			force = false
		case <-r.runsWake:
			force = true
		}
	}
}

func (r *runner) refreshRuns(ctx context.Context, updates chan<- struct{}, force bool) {
	r.mu.Lock()
	executing := r.page != nil && slices.ContainsFunc(r.page.Agents, ui.Row.IsExecuting)
	needed := r.choice == browseRuns || !r.pinned() && (force || !executing || r.errText != "")
	session := r.cfg.Session
	r.mu.Unlock()
	if !needed {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, apiTimeout)
	runs, err := r.cfg.API.Runs(pctx, session)
	cancel()
	if err != nil {
		r.setRunsErr(err.Error())
		notify(updates)
		return
	}
	r.setRunsErr("")
	r.applyRuns(runs)
	notify(updates)
}

func (r *runner) pinned() bool {
	return r.choice == fixedRun || r.browser.editing || r.browser.filtered() || r.sel.id != "" || r.sel.fault || r.history.open
}

// Use the same order for automatic following and the run picker. A new
// queued run must not hide an older run that is already executing.
func (r *runner) applyRuns(runs []api.RunSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	slices.SortFunc(runs, api.CompareActivity)
	r.runs = runs
	if r.choice == chooseOnStart {
		r.choice = browseRuns
		if len(runs) > 0 && runs[0].Priority() >= api.RunQueued &&
			(len(runs) == 1 || runs[0].Priority() > runs[1].Priority()) {
			r.choice = followRun
		}
	}
	if r.choice == browseRuns {
		r.syncPickerSelectionLocked()
		return
	}
	if r.pinned() {
		return
	}
	if len(runs) == 0 {
		r.switchRunLocked("")
	} else if runs[0].Priority() >= api.RunQueued || !slices.ContainsFunc(runs, func(run api.RunSummary) bool { return string(run.ID) == r.activeID }) {
		// Stay on a just-settled result while it exists. A successful empty
		// or pruned run listing replaces an otherwise stale watch.
		r.switchRunLocked(string(runs[0].ID))
	}
}

// snapshot copies the render state under the lock so the main loop can
// render without racing the background goroutines.
func (r *runner) snapshot(now time.Time) Snapshot {
	r.mu.Lock()
	r.updateHostsLocked(now)
	streams := make(map[string]*AgentStream, len(r.streams))
	for id, st := range r.streams {
		cp := *st
		streams[id] = &cp
	}
	if r.history.open && len(r.history.items) == 0 {
		if r.history.boardMode {
			r.history.items = boardHistoryRows(r.page, r.cfg.Options.Scrub, r.history.boardAll)
			r.history.boardKeys = boardStateSnapshot(r.page)
		} else {
			r.history.items = historyRows(r.page, r.cfg.Options.Scrub)
		}
	}
	repoChoices, repoLabels := pickerRepoChoices(r.runs)
	repoLabel := ""
	if r.pickerRepo.Value != "" {
		repoLabel = repoLabels[r.pickerRepo]
		if repoLabel == "" {
			repoLabel = api.RepoDisplayLabel(r.pickerRepo.Value, r.pickerRepo.Value)
		}
	}
	snap := r.monitorSnapshotLocked()
	snap.Streams, snap.Now = streams, now
	snap.PickerRepoLabel, snap.PickerRepoCount = repoLabel, len(repoChoices)
	if snap.Picking && r.errText != "" {
		snap.Page = nil
	}
	if r.choice == browseRuns && r.runsErr != "" || r.page == nil && r.errText == "" {
		snap.ErrText = r.runsErr
	}
	r.mu.Unlock()
	snap.prepareBrowser(r.cfg.Options)
	if snap.Picking {
		filtered := filterPickerRuns(snap.Runs, snap.PickerOpenOnly, snap.PickerRepo)
		snap.Runs = snap.PickerSort.order(filtered, snap.Page)
	}
	return snap
}

func (r *runner) syncPickerSelectionLocked() {
	if r.pickerRepo.Value != "" {
		choices, _ := pickerRepoChoices(r.runs)
		if !slices.Contains(choices, r.pickerRepo) {
			r.pickerRepo = api.RepoIdentity{}
		}
	}
	visible := filterPickerRuns(r.runs, r.pickerOpenOnly, r.pickerRepo)
	visible = r.pickerSort.order(visible, r.page)
	if len(visible) == 0 {
		r.switchRunLocked("")
		return
	}
	if !slices.ContainsFunc(visible, func(run api.RunSummary) bool { return string(run.ID) == r.pickerID }) {
		r.switchRunLocked(string(visible[0].ID))
	}
}

func (r *runner) monitorSnapshotLocked() Snapshot {
	snap := Snapshot{
		index: r.index, browser: r.browser, group: r.sel.group, history: r.history, ProgressLog: r.progressLog, Page: r.page, hosts: r.hosts, knownNodes: r.knownNodes,
		Fleet: r.fleet, FleetID: r.fleetID, LocalNode: r.cfg.LocalNode,
		SelectedID: r.sel.id, Session: r.cfg.Session, Manual: r.pinned(),
		HideSidebar: r.hideSidebar, Picking: r.choice == browseRuns, PickerID: r.pickerID, PickerSort: r.pickerSort,
		PickerOpenOnly: r.pickerOpenOnly, PickerRepo: r.pickerRepo, PickerTotalRuns: len(r.runs), Runs: r.runs, Help: r.help,
		View: r.sel.view, Scroll: r.sel.scroll, CheckIndex: r.sel.check, MessageID: r.sel.messageID, ItemID: r.sel.itemID,
		ShowFault: r.sel.fault, ErrText: r.errText,
	}
	snap.Nodes, snap.NodesStale = r.nodes, r.nodesStale
	if r.sel.focus {
		snap.PinnedID = r.sel.id
	}
	if r.help {
		snap.Scroll = r.helpScroll
	}
	return snap
}

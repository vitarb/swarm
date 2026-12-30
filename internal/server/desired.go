package server

import (
	"slices"
	"sort"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Desired state is derived from the fold on every poll and never stored.

// MustStop reports whether an attempt has to stop: its task was cancelled,
// accepted, superseded by a newer SpecRev, another attempt already won it,
// or the run is closed.
func MustStop(run *model.Run, a *model.Attempt) bool {
	t := run.Tasks[a.Task]
	return run.Status == model.StatusClosed || t.Cancelled != nil || t.Accepted != nil ||
		a.SpecRev != t.SpecRev || (t.Winner != "" && t.Winner != a.ID)
}

// Direct notes follow the task across retries. Board notices belong only to
// the target attempt. Both indexes store ordered event sequences on write and replay.
type inboxIndex[K comparable] map[K][]uint64

func (idx inboxIndex[K]) add(id K, seq uint64) {
	seqs := idx[id]
	if len(seqs) == 0 || seqs[len(seqs)-1] != seq {
		idx[id] = append(seqs, seq)
	}
}

func (idx inboxIndex[K]) after(id K, confirmed uint64) []uint64 {
	seqs := idx[id]
	if len(seqs) == 0 || seqs[len(seqs)-1] <= confirmed {
		return nil
	}
	start := sort.Search(len(seqs), func(i int) bool { return seqs[i] > confirmed })
	return seqs[start:]
}

// owedForAttempt returns the messages an active governing attempt should
// receive in its inbox after confirmed seq, combining ordinary task-addressed
// messages with attempt-scoped Board notifications.
//
// Ordered delivery barrier: while an attempt is still PhasePlaced (before
// AttemptStarted records the exact Board.IDs materialized into /inputs/_board.md),
// ordinary messages continue to deliver in sequence order until the first
// unresolved Board notification targeting this attempt, at which point delivery
// pauses so later messages never advance the inbox watermark past it.
func (rs *runState) owedForAttempt(a *model.Attempt, confirmed uint64) []model.Message {
	run := rs.run
	if a.Lost != nil {
		return nil
	}
	direct := rs.inboxes.after(a.Task, confirmed)
	notices := rs.boardNotices.after(a.ID, confirmed)
	if len(direct) == 0 && len(notices) == 0 {
		return nil
	}
	if g := run.Tasks[a.Task].GoverningAttempt(); g == nil || g.ID != a.ID {
		return nil
	}
	if a.Started.IsZero() && len(notices) > 0 {
		// Apply the startup barrier before allocating the response.
		end, _ := slices.BinarySearch(direct, notices[0])
		direct, notices = direct[:end], nil
	}
	// Merge in event order without reserving space for stale notices.
	out := make([]model.Message, 0, len(direct))
	for len(direct) > 0 || len(notices) > 0 {
		var seq uint64
		if len(notices) == 0 || len(direct) > 0 && direct[0] < notices[0] {
			seq, direct = direct[0], direct[1:]
		} else {
			seq, notices = notices[0], notices[1:]
		}
		ev := rs.events[seq-1]
		m := model.Message{Seq: seq, Time: ev.Time, MessagePosted: *ev.Body.(*model.MessagePosted)}
		if m.To != model.AddrBoard {
			out = append(out, m)
			continue
		}
		// Suppress if startup /inputs/_board.md already materialized this exact entry.
		if a.Board != nil && slices.Contains(a.Board.IDs, m.ID) {
			continue
		}
		if m.Kind == model.MsgRetraction {
			body := strings.TrimSpace(m.Body)
			if body != "" {
				body = "[board retraction " + m.ID + " retracts " + m.Supersedes + "] " + body
			} else {
				body = "[board retraction " + m.ID + "] Prior board entry " + m.Supersedes + " was retracted."
			}
			out = append(out, projectBoardInboxNote(m, a.Task, body))
			continue
		}
		entry, ok := run.BoardEntry(m.ID)
		if !ok || !entry.Active() {
			// Suppress superseded, retracted, or invalidated undelivered notifications.
			continue
		}
		if entry.Validity == model.BoardPartial {
			pins := func(in model.Input) bool { return in.Attempt == entry.Attempt }
			if !slices.ContainsFunc(a.From, pins) && !slices.ContainsFunc(a.Ref, pins) {
				continue
			}
		}
		header := "[" + string(m.Kind) + " " + m.ID
		if m.Supersedes != "" {
			header += " supersedes " + m.Supersedes
		}
		header += "] "
		out = append(out, projectBoardInboxNote(m, a.Task, header+m.Body))
	}
	return out
}

func projectBoardInboxNote(m model.Message, task model.TaskID, body string) model.Message {
	return model.Message{
		Seq:  m.Seq,
		Time: m.Time,
		MessagePosted: model.MessagePosted{
			ID:         m.ID,
			From:       m.From,
			To:         string(task),
			Recipients: []string{string(task)},
			Kind:       model.MsgNote,
			Body:       body,
			Track:      m.Track,
			Supersedes: m.Supersedes,
		},
	}
}

// assignment is everything a node needs to run attempt a.
func assignment(run *model.Run, a *model.Attempt) api.Assignment {
	t := run.Tasks[a.Task]
	spec := t.SpecAt(a.SpecRev)
	if spec.Kind == model.KindAgent {
		spec.Model = a.ResolvedModel(spec)
	}
	base := run.Base
	if spec.Base != nil && spec.Base.Commit != "" && spec.Base.Tree != "" {
		base = *spec.Base
	}
	asg := api.Assignment{
		Run: run.ID, Attempt: a.ID, N: a.N, Epoch: a.Epoch, Task: spec,
		Base: base, Workspace: run.Spec.Workspace,
	}
	if spec.Kind == model.KindAgent {
		allow := run.EffectiveChildAllowance(a.Task)
		asg.EffectiveChildAllowance = &allow
		asg.RemainingRunBudget = run.RemainingRunBudget()
	}
	if eligibleForAutoChecks(run, spec) {
		for _, c := range run.Spec.Checks {
			asg.AutoChecks = append(asg.AutoChecks, api.CheckRef{
				Name:     c.Name,
				Command:  c.Command,
				Required: c.Required,
			})
		}
	}
	for _, in := range a.From {
		ref := api.ResultRef{Task: in.Task, Attempt: in.Attempt}
		if p := run.Attempt(in.Attempt).Result.Patch; p != nil {
			ref.Commit, ref.Tree = p.Commit, p.Tree
		}
		asg.From = append(asg.From, ref)
	}
	for _, in := range slices.Concat(a.From, a.Ref) {
		inAtt := run.Attempt(in.Attempt)
		var inSpec model.TaskSpec
		if inTask := run.Tasks[in.Task]; inTask != nil {
			inSpec = inTask.SpecAt(inAtt.SpecRev)
		}
		if files := inputFilesWithSpec(inSpec, inAtt.Result); len(files) > 0 {
			asg.Inputs = append(asg.Inputs, api.PublishedRef{Task: in.Task, Attempt: in.Attempt, Files: files})
		}
	}
	for _, in := range a.OptionalRef {
		opt := api.OptionalRef{
			Task:        in.Task,
			Attempt:     in.Attempt,
			Disposition: in.Disposition,
		}
		if (in.Disposition == model.OptUsable || in.Disposition == model.OptPartial) && in.Attempt != "" {
			if inAtt := run.Attempt(in.Attempt); inAtt != nil && inAtt.Result != nil {
				opt.Files = advisoryInputFiles(inAtt.Result)
			}
		}
		asg.OptionalInputs = append(asg.OptionalInputs, opt)
	}
	// A retry starts on a clean workspace; mount the most recent prior
	// attempt's partial outputs for salvage. Captured outputs keep their
	// fixed names (/inputs/_prev/diff.patch, /inputs/_prev/result.md) while
	// published files go under /inputs/_prev/published/, so a published path
	// can never collide with a captured one.
	if spec.Kind == model.KindAgent && a.N > 1 {
		for i := len(t.Attempts) - 1; i >= 0; i-- {
			cand := t.Attempts[i]
			if cand.N >= a.N || cand.Result == nil {
				continue // the current attempt itself, or one that died without a result
			}
			r := cand.Result
			if r.Patch != nil && r.Patch.Bytes > 0 && r.Patch.Digest != "" {
				asg.PrevPatch = &model.File{Path: DiffFile, Digest: r.Patch.Digest, Size: int64(r.Patch.Bytes)}
			}
			// Carry PrevCommit and PrevStartTree whenever a result commit was
			// captured—even if Patch.Bytes == 0 (for example, a downstream edit
			// that reverted files back to the run base still has a non-empty
			// delta relative to its own start tree).
			if r.Patch != nil && r.Patch.Commit != "" {
				asg.PrevCommit = r.Patch.Commit
				asg.PrevStartTree = cand.StartTree
			}
			if r.Result != "" {
				asg.PrevResult = &model.File{Path: AnswerFile, Digest: r.Result}
			}
			asg.PrevPublished = append(asg.PrevPublished, r.Published...)
			if asg.PrevPatch != nil || asg.PrevCommit != "" || asg.PrevResult != nil || len(asg.PrevPublished) > 0 {
				asg.PrevAttempt = cand.N
				break
			}
		}
	}
	if peers := run.EligiblePeers(a.Task, true); len(peers) > 0 {
		asg.PeerCount = len(peers)
		n := min(len(peers), maxAssignmentPeers)
		asg.Peers = make([]api.PeerRef, n)
		for i := range n {
			p := peers[i]
			asg.Peers[i] = api.PeerRef{
				ID:       p.Spec.ID,
				Title:    clipRunes(p.Spec.Title, 48),
				Role:     p.Spec.Role,
				Stage:    p.Spec.Stage,
				ReadOnly: p.Spec.ReadOnly,
			}
		}
	}
	if spec.Kind == model.KindAgent && !spec.Isolated {
		board, omitted := selectAssignmentBoard(run, t, a)
		if len(board) > 0 {
			asg.Board = board
			asg.BoardThrough = run.Seq
			asg.BoardOmitted = omitted
		}
		asg.BoardWritable = hasBoardAudience(run, t, asg.EffectiveChildAllowance)
	}
	return asg
}

const (
	maxAssignmentPeers      = 16
	maxAssignmentBoardItems = 16
	maxAssignmentBoardBytes = 4096
)

// selectAssignmentBoard picks eligible Run Blackboard entries within a
// deterministic byte/entry ceiling, prioritizing Lead decisions and warnings
// before newest findings, and returns the selected entries in chronological
// Seq order plus the count of omitted eligible entries.
func selectAssignmentBoard(run *model.Run, consumer *model.Task, a *model.Attempt) ([]api.BoardEntry, int) {
	eligible := run.EligibleBoard(consumer, a.From, a.Ref)
	if len(eligible) == 0 {
		return nil, 0
	}
	// Reserve room for file header (~140B) and omission footer (~60B).
	budget := maxAssignmentBoardBytes - 200
	var high, normal []model.BoardEntry
	for _, e := range eligible {
		if e.Kind == model.MsgDecision || e.Kind == model.MsgWarning {
			high = append(high, e)
		} else {
			normal = append(normal, e)
		}
	}
	// Select newest-first within each priority tier.
	var picked []model.BoardEntry
	used := 0
	addFrom := func(src []model.BoardEntry) {
		for i := len(src) - 1; i >= 0; i-- {
			if len(picked) >= maxAssignmentBoardItems {
				return
			}
			// Approximate rendered line overhead (~96 bytes for metadata prefix).
			cost := len(src[i].Body) + 96
			if len(picked) > 0 && used+cost > budget {
				continue
			}
			picked = append(picked, src[i])
			used += cost
		}
	}
	addFrom(high)
	addFrom(normal)
	slices.SortFunc(picked, func(x, y model.BoardEntry) int {
		if x.Seq < y.Seq {
			return -1
		}
		if x.Seq > y.Seq {
			return 1
		}
		return 0
	})
	out := make([]api.BoardEntry, len(picked))
	for i, e := range picked {
		out[i] = api.BoardEntry{
			Run:        run.ID,
			Seq:        e.Seq,
			ID:         e.ID,
			Time:       e.Time,
			From:       e.From,
			Attempt:    e.Attempt,
			Kind:       e.Kind,
			Track:      e.Track,
			Body:       e.Body,
			Validity:   e.Validity,
			Supersedes: e.Supersedes,
		}
	}
	return out, len(eligible) - len(out)
}

// hasBoardAudience reports whether a non-isolated agent task has an actual
// sibling or downstream board audience (avoiding producer prompt overhead on
// solo or terminal independent review/accept tasks).
func hasBoardAudience(run *model.Run, t *model.Task, childAllow *int) bool {
	if t == nil || t.Spec.Isolated || t.Spec.Track == "" {
		return false
	}
	if len(run.EligiblePeers(t.Spec.ID, false)) > 0 {
		return true
	}
	if childAllow != nil && *childAllow > 0 {
		return true
	}
	for _, id := range run.Order {
		other := run.Tasks[id]
		if other.Spec.ID == t.Spec.ID || other.Spec.Kind != model.KindAgent || other.Cancelled != nil || other.Spec.Isolated {
			continue
		}
		if slices.Contains(other.Spec.From, t.Spec.ID) || slices.Contains(other.Spec.Ref, t.Spec.ID) || slices.Contains(other.Spec.OptionalRef, t.Spec.ID) {
			return true
		}
	}
	switch t.Spec.Stage {
	case "scout", "plan", "build", "impl", "fix":
		return true
	}
	return false
}

func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// AnswerFile, DiffFile, and PromptFile are where an input's final answer,
// patch, and winning-revision assignment prompt appear under /inputs/<id>/.
const (
	AnswerFile = "result.md"
	DiffFile   = "diff.patch"
	PromptFile = "prompt.md"
)

func collidesReserved(p, name string) bool {
	return p == name || strings.HasPrefix(p, name+"/")
}

// inputFiles is what a finished attempt hands to the tasks built on it: its
// final answer, its patch (when non-empty), then the files it published.
func inputFiles(r *model.AttemptFinished) []model.File {
	return inputFilesWithSpec(model.TaskSpec{}, r)
}

// inputFilesWithSpec extends inputFiles with the winning attempt's revision-
// pinned prompt (prompt.md) when present. Reserved files and their descendant
// subtrees take precedence over published files of the same path.
func inputFilesWithSpec(spec model.TaskSpec, r *model.AttemptFinished) []model.File {
	if r == nil {
		return nil
	}
	var files []model.File
	hasAnswer := r.Result != ""
	hasPatch := r.Patch != nil && r.Patch.Bytes > 0 && r.Patch.Digest != ""
	hasPrompt := spec.Prompt != ""
	if hasAnswer {
		files = append(files, model.File{Path: AnswerFile, Digest: r.Result})
	}
	if hasPatch {
		files = append(files, model.File{Path: DiffFile, Digest: r.Patch.Digest, Size: int64(r.Patch.Bytes)})
	}
	if hasPrompt {
		files = append(files, model.File{Path: PromptFile, Digest: spec.Prompt})
	}
	for _, f := range r.Published {
		if (hasAnswer && collidesReserved(f.Path, AnswerFile)) ||
			(hasPatch && collidesReserved(f.Path, DiffFile)) ||
			(hasPrompt && collidesReserved(f.Path, PromptFile)) {
			continue
		}
		files = append(files, f)
	}
	return files
}

// advisoryInputFiles returns strictly advisory artifacts for optional_ref
// consumers: final result text (result.md) and files published to /publish/.
// Partial or broken code diffs (diff.patch) and prompts (prompt.md) are
// intentionally excluded.
func advisoryInputFiles(r *model.AttemptFinished) []model.File {
	if r == nil {
		return nil
	}
	var files []model.File
	hasAnswer := r.Result != ""
	if hasAnswer {
		files = append(files, model.File{Path: AnswerFile, Digest: r.Result})
	}
	for _, f := range r.Published {
		if hasAnswer && collidesReserved(f.Path, AnswerFile) {
			continue
		}
		files = append(files, f)
	}
	return files
}

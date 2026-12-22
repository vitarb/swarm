package server

import (
	"slices"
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

// Owed returns the messages addressed to task that are newer than the inbox
// seq its node confirmed.
func Owed(run *model.Run, task model.TaskID, confirmed uint64) []model.Message {
	var out []model.Message
	for _, m := range run.Messages {
		if m.Seq > confirmed && slices.Contains(m.Recipients, string(task)) {
			out = append(out, m)
		}
	}
	return out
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
	return asg
}

const maxAssignmentPeers = 16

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

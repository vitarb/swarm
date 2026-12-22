package model

import "slices"

// Refs returns every artifact digest and commit the run names, sorted and
// deduplicated. The server prunes what no remaining run refers to.
func (r *Run) Refs() (artifacts []Digest, commits []GitHash) {
	add := func(d Digest) {
		if d.Valid() {
			artifacts = append(artifacts, d)
		}
	}
	commit := func(h GitHash) {
		if h.Valid() {
			commits = append(commits, h)
		}
	}
	commit(r.Base.Commit)
	for _, t := range r.Tasks {
		addSpec(&t.Spec, add, commit)
		for i := range t.PriorSpecs {
			addSpec(&t.PriorSpecs[i].Spec, add, commit)
		}
		for _, a := range t.Attempts {
			if a.Result != nil {
				addResult(a.Result, add, commit)
			}
		}
	}
	for _, m := range r.Messages {
		for _, f := range m.Artifacts {
			add(f.Digest)
		}
	}
	for _, ap := range r.Applied {
		add(ap.Patch)
	}
	slices.Sort(artifacts)
	slices.Sort(commits)
	return slices.Compact(artifacts), slices.Compact(commits)
}

func addSpec(s *TaskSpec, add func(Digest), commit func(GitHash)) {
	add(s.Prompt)
	if s.Base != nil {
		commit(s.Base.Commit)
	}
	for _, f := range s.DiffInputs {
		add(f.Digest)
	}
	for _, f := range s.InputFiles {
		add(f.Digest)
	}
}

func addResult(res *AttemptFinished, add func(Digest), commit func(GitHash)) {
	add(res.Result)
	if res.Patch != nil {
		add(res.Patch.Digest)
		commit(res.Patch.Commit)
	}
	if res.Check != nil {
		add(res.Check.Log)
	}
	for _, f := range res.Published {
		add(f.Digest)
	}
}

package model

import "slices"

// Refs returns every artifact digest and commit the run names, sorted and
// deduplicated. The server prunes what no remaining run refers to.
func (r *Run) Refs() (artifacts []Digest, commits []GitHash) {
	var refs references
	refs.commit(r.Base.Commit)
	for _, t := range r.Tasks {
		refs.spec(&t.Spec)
		for i := range t.PriorSpecs {
			refs.spec(&t.PriorSpecs[i].Spec)
		}
		for _, a := range t.Attempts {
			if a.Result != nil {
				refs.result(a.Result)
			}
		}
	}
	for _, m := range r.Messages {
		for _, f := range m.Artifacts {
			refs.add(f.Digest)
		}
	}
	for _, ap := range r.Applied {
		refs.add(ap.Patch)
	}
	return refs.sorted()
}

// EventRefs collects references even when an older run's events decode but
// cannot be folded under the current rules. Include every spec revision.
func EventRefs(events []Event) ([]Digest, []GitHash) {
	var refs references
	for _, ev := range events {
		switch b := ev.Body.(type) {
		case *RunCreated:
			refs.commit(b.Base.Commit)
		case *TaskDeclared:
			refs.spec(&b.Spec)
		case *TaskUpdated:
			refs.spec(&b.Spec)
		case *AttemptCreated:
			for _, in := range b.From {
				refs.add(in.Patch)
			}
			for _, in := range b.Ref {
				refs.add(in.Patch)
			}
		case *AttemptFinished:
			refs.result(b)
		case *MessagePosted:
			for _, f := range b.Artifacts {
				refs.add(f.Digest)
			}
		case *IntegrationApplied:
			refs.add(b.Patch)
		}
	}
	return refs.sorted()
}

type references struct {
	artifacts []Digest
	commits   []GitHash
}

func (r *references) add(d Digest) {
	if d.Valid() {
		r.artifacts = append(r.artifacts, d)
	}
}

func (r *references) commit(h GitHash) {
	if h.Valid() {
		r.commits = append(r.commits, h)
	}
}

func (r *references) sorted() ([]Digest, []GitHash) {
	slices.Sort(r.artifacts)
	slices.Sort(r.commits)
	return slices.Compact(r.artifacts), slices.Compact(r.commits)
}

func (r *references) spec(s *TaskSpec) {
	r.add(s.Prompt)
	if s.Base != nil {
		r.commit(s.Base.Commit)
	}
	for _, f := range s.DiffInputs {
		r.add(f.Digest)
	}
	for _, f := range s.InputFiles {
		r.add(f.Digest)
	}
}

func (r *references) result(res *AttemptFinished) {
	r.add(res.Result)
	if res.Patch != nil {
		r.add(res.Patch.Digest)
		r.commit(res.Patch.Commit)
	}
	if res.Check != nil {
		r.add(res.Check.Log)
	}
	for _, f := range res.Published {
		r.add(f.Digest)
	}
}

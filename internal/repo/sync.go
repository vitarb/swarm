package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/vitarb/swarm/internal/model"
)

// ErrMissing: the store does not hold the commit asked for.
var ErrMissing = errors.New("not in the object store")

// offer bounds how much history one side lists for the other. Snapshots form
// a chain and a result sits a few commits above its base, so the nearest
// commit both sides hold is almost always within a handful.
const offer = 64

// Remote is another machine's object store as the API exposes it; an
// *api.Client is one.
type Remote interface {
	// GitHave returns the given commits the remote holds.
	GitHave(ctx context.Context, commits []model.GitHash) ([]model.GitHash, error)
	// GitAncestry returns a commit the remote holds and its nearest
	// ancestors, newest first.
	GitAncestry(ctx context.Context, commit model.GitHash) ([]model.GitHash, error)
	// PutBundle imports a bundle into the remote.
	PutBundle(ctx context.Context, bundle io.Reader) error
	// GetBundle opens a bundle of want without what is reachable from have.
	GetBundle(ctx context.Context, want model.GitHash, have []model.GitHash) (io.ReadCloser, error)
}

// Push makes sure the remote holds commit, sending only the objects it lacks.
func (s *Store) Push(ctx context.Context, r Remote, commit model.GitHash) error {
	chain, err := s.Ancestry(ctx, commit, offer)
	if err != nil {
		return err
	}
	have, err := r.GitHave(ctx, chain)
	if err != nil {
		return err
	}
	if slices.Contains(have, commit) {
		return nil
	}
	// A cancelled context ends the bundling if the upload stops early.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pw.CloseWithError(s.WriteBundle(ctx, pw, commit, have...))
	}()
	err = r.PutBundle(ctx, pr)
	pr.CloseWithError(err)
	cancel()
	<-done
	if err != nil {
		return fmt.Errorf("repo: push %s: %w", commit, err)
	}
	return nil
}

// Fetch makes sure this store holds commit, asking the remote only for the
// objects missing here.
func (s *Store) Fetch(ctx context.Context, r Remote, commit model.GitHash) error {
	if got, err := s.Has(ctx, commit); err != nil || len(got) == 1 {
		return err
	}
	chain, err := r.GitAncestry(ctx, commit)
	if err != nil {
		return fmt.Errorf("repo: fetch %s: %w", commit, err)
	}
	have, err := s.Has(ctx, chain...)
	if err != nil {
		return err
	}
	body, err := r.GetBundle(ctx, commit, have)
	if err != nil {
		return fmt.Errorf("repo: fetch %s: %w", commit, err)
	}
	defer body.Close()
	tips, err := s.ReadBundle(ctx, body)
	if err != nil {
		return fmt.Errorf("repo: fetch %s: %w", commit, err)
	}
	if !slices.Contains(tips, commit) {
		return fmt.Errorf("repo: fetch %s: the bundle carries %v instead", commit, tips)
	}
	return nil
}

// Serve answers a Remote's calls from this store. It is what the server's
// git routes call, and what tests use in place of a network.
type Serve struct{ Store *Store }

func (v Serve) GitHave(ctx context.Context, commits []model.GitHash) ([]model.GitHash, error) {
	return v.Store.Has(ctx, commits...)
}

func (v Serve) GitAncestry(ctx context.Context, commit model.GitHash) ([]model.GitHash, error) {
	if got, err := v.Store.Has(ctx, commit); err != nil {
		return nil, err
	} else if len(got) == 0 {
		return nil, fmt.Errorf("repo: commit %s: %w", commit, ErrMissing)
	}
	return v.Store.Ancestry(ctx, commit, offer)
}

func (v Serve) PutBundle(ctx context.Context, bundle io.Reader) error {
	_, err := v.Store.ReadBundle(ctx, bundle)
	return err
}

// GetBundle ignores haves this store does not hold: a client may offer
// commits from another repository.
func (v Serve) GetBundle(ctx context.Context, want model.GitHash, have []model.GitHash) (io.ReadCloser, error) {
	if got, err := v.Store.Has(ctx, want); err != nil {
		return nil, err
	} else if len(got) == 0 {
		return nil, fmt.Errorf("repo: commit %s: %w", want, ErrMissing)
	}
	have, err := v.Store.Has(ctx, have...)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(v.Store.WriteBundle(ctx, pw, want, have...)) }()
	return pr, nil
}

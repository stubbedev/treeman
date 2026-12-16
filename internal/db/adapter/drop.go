package adapter

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sync/errgroup"
)

// Gate admits one database drop against a budget shared with other
// work on the server, returning the release of what it acquired. It
// fails only when ctx ends first.
type Gate func(ctx context.Context) (release func(), err error)

// Ungated admits every drop at once.
func Ungated(context.Context) (func(), error) { return func() {}, nil }

// DropLimit is how many databases DropEach drops at once on a server
// whose driver sets no wider pool.
const DropLimit = 4

// DropEach drops every name through drop, at most limit at a time and
// each once admit lets it in. A failed name does not stop the others:
// it returns the names it dropped, in input order, and the joined
// errors of the rest, each naming its database.
func DropEach(
	ctx context.Context,
	names []string,
	limit int,
	admit Gate,
	drop func(context.Context, string) error,
) ([]string, error) {
	errs := make([]error, len(names))
	var g errgroup.Group
	g.SetLimit(max(1, min(limit, len(names))))
	for i, n := range names {
		g.Go(func() error {
			if err := dropAdmitted(ctx, n, admit, drop); err != nil {
				errs[i] = fmt.Errorf("drop %s: %w", n, err)
			}
			return nil
		})
	}
	_ = g.Wait()
	dropped := make([]string, 0, len(names))
	for i, n := range names {
		if errs[i] == nil {
			dropped = append(dropped, n)
		}
	}
	return dropped, errors.Join(errs...)
}

func dropAdmitted(ctx context.Context, name string, admit Gate, drop func(context.Context, string) error) error {
	release, err := admit(ctx)
	if err != nil {
		return err
	}
	defer release()
	return drop(ctx, name)
}

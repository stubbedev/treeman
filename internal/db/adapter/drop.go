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
	groups := make([][]string, len(names))
	for i, n := range names {
		groups[i] = []string{n}
	}
	return DropGroups(ctx, groups, limit, admit, drop)
}

// DropGroups drops every group's names one after another under one
// admission, at most limit groups at a time, for databases that cannot
// be dropped concurrently with each other. A failed name does not stop
// the others: it returns the names it dropped, in group order, and the
// joined errors of the rest, each naming its database.
func DropGroups(
	ctx context.Context,
	groups [][]string,
	limit int,
	admit Gate,
	drop func(context.Context, string) error,
) ([]string, error) {
	errs := make([][]error, len(groups))
	var g errgroup.Group
	g.SetLimit(max(1, min(limit, len(groups))))
	for i, group := range groups {
		g.Go(func() error {
			errs[i] = dropGroupAdmitted(ctx, group, admit, drop)
			return nil
		})
	}
	_ = g.Wait()
	var dropped []string
	var failed []error
	for i, group := range groups {
		for j, n := range group {
			if errs[i][j] != nil {
				failed = append(failed, fmt.Errorf("drop %s: %w", n, errs[i][j]))
				continue
			}
			dropped = append(dropped, n)
		}
	}
	return dropped, errors.Join(failed...)
}

func dropGroupAdmitted(ctx context.Context, group []string, admit Gate, drop func(context.Context, string) error) []error {
	errs := make([]error, len(group))
	release, err := admit(ctx)
	if err != nil {
		for j := range errs {
			errs[j] = err
		}
		return errs
	}
	defer release()
	for j, n := range group {
		errs[j] = drop(ctx, n)
	}
	return errs
}

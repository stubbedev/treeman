package snapshot

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	"github.com/stubbedev/treeman/internal/engine"
)

// PrewarmSuffix joins a template name to its pre-warmed spare-clone
// slot names: `<template>_spare<slot>`. Spares are fully-restored
// copies of the template kept idle so a cache-hit prepare can claim
// one via a constant-time rename instead of paying a full restore.
const PrewarmSuffix = "_spare"

// SpareName returns the database name for `template`'s spare slot.
// Slots are 1-based so the names read naturally next to test-clone
// `_w1.._wN` fanout names.
func SpareName(template string, slot int) string {
	return template + PrewarmSuffix + strconv.Itoa(slot)
}

func spareNames(template string, from uint32) []string {
	if from > config.MaxPrewarm {
		return nil
	}
	names := make([]string, 0, config.MaxPrewarm-from+1)
	for slot := from; slot <= config.MaxPrewarm; slot++ {
		names = append(names, SpareName(template, int(slot)))
	}
	return names
}

func ExistingSpares(ctx context.Context, conn engine_conn.Conn, fam engine.Family, template string, from uint32) ([]string, error) {
	if !config.PrewarmCapableEngines[string(fam)] {
		return nil, nil
	}
	prober, ok := conn.(engine_conn.NameProber)
	if !ok {
		return nil, fmt.Errorf("%s: the connection cannot probe the spares of %s by name", fam, template)
	}
	names, err := prober.ExistingNames(ctx, spareNames(template, from))
	if err != nil {
		return nil, fmt.Errorf("probe the spares of %s: %w", template, err)
	}
	return names, nil
}

func DropSpares(ctx context.Context, conn engine_conn.Conn, fam engine.Family, template string, from uint32) error {
	names, err := ExistingSpares(ctx, conn, fam, template, from)
	if err != nil {
		return err
	}
	return dropNames(ctx, conn, fam, names)
}

func dropNames(ctx context.Context, conn engine_conn.Conn, fam engine.Family, names []string) error {
	var errs []error
	for _, n := range names {
		if err := conn.DropSnapshot(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("drop %s %s: %w", fam, n, err))
		}
	}
	return errors.Join(errs...)
}

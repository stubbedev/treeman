package mysql

import (
	"context"
	"fmt"
	"strings"
)

type schemaLink struct{ from, to string }

func (d *Driver) crossSchemaLinks(ctx context.Context, names []string) ([]schemaLink, error) {
	if len(names) < 2 {
		return nil, nil
	}
	args := make([]any, 0, 2*len(names))
	for range 2 {
		for _, n := range names {
			args = append(args, n)
		}
	}
	rows, err := d.DB.QueryContext(ctx, crossSchemaLinksQuery(len(names)), args...)
	if err != nil {
		return nil, fmt.Errorf("list the foreign keys linking %v: %w", names, err)
	}
	defer func() { _ = rows.Close() }()
	var links []schemaLink
	for rows.Next() {
		var l schemaLink
		if err := rows.Scan(&l.from, &l.to); err != nil {
			return nil, fmt.Errorf("list the foreign keys linking %v: %w", names, err)
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the foreign keys linking %v: %w", names, err)
	}
	return links, nil
}

func crossSchemaLinksQuery(n int) string {
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")"
	return `SELECT DISTINCT CONVERT(CONSTRAINT_SCHEMA USING utf8mb4), CONVERT(UNIQUE_CONSTRAINT_SCHEMA USING utf8mb4)
		FROM information_schema.REFERENTIAL_CONSTRAINTS
		WHERE CONSTRAINT_SCHEMA <> UNIQUE_CONSTRAINT_SCHEMA
		  AND CONSTRAINT_SCHEMA IN ` + in + `
		  AND UNIQUE_CONSTRAINT_SCHEMA IN ` + in
}

func linkedGroups(names []string, links []schemaLink) [][]string {
	root := make([]int, len(names))
	index := make(map[string]int, len(names))
	for i, n := range names {
		root[i] = i
		index[n] = i
	}
	var find func(int) int
	find = func(i int) int {
		if root[i] != i {
			root[i] = find(root[i])
		}
		return root[i]
	}
	for _, l := range links {
		a, okA := index[l.from]
		b, okB := index[l.to]
		if !okA || !okB {
			continue
		}
		ra, rb := find(a), find(b)
		root[max(ra, rb)] = min(ra, rb)
	}
	slot := make(map[int]int, len(names))
	var groups [][]string
	for i, n := range names {
		r := find(i)
		g, ok := slot[r]
		if !ok {
			g = len(groups)
			slot[r] = g
			groups = append(groups, nil)
		}
		groups[g] = append(groups[g], n)
	}
	return groups
}

package ui

import (
	"fmt"
	"io"
	"strings"
)

// Table is a tabular view: rendered aligned under a bold header for a
// person (ANSI-aware width math, so coloured cells keep alignment), or
// as tab-separated records for a program.
type Table struct {
	headers  []string
	rows     [][]string
	gap      string
	maxWidth int // 0 = no fitting (natural widths, may wrap)
	pathCol  int
	fitPath  bool
}

// NewTable builds a table with the given column headers. The first
// row of the rendered output is the bolded header row.
func NewTable(headers ...string) *Table {
	return &Table{headers: headers, gap: "  "}
}

// Row appends one row. Pass cells as styled strings (Green/Cyan/etc.)
// — the renderer strips ANSI before measuring width.
func (t *Table) Row(cells ...string) {
	t.rows = append(t.rows, cells)
}

// SetWidth caps the table's total rendered width: when the natural
// column widths would exceed w, the LAST column (the one carrying the
// unbounded payload — PATH, COMMAND) shrinks and its cells are
// truncated with an ellipsis instead of wrapping on narrow terminals,
// unless SetPathColumn names a column to shrink from the left instead.
// Returns the table for chaining.
func (t *Table) SetWidth(w int) *Table {
	t.maxWidth = w
	return t
}

// SetPathColumn marks index as the path column: when the table would
// exceed its width budget, that column shrinks and its cells lose
// leading path segments (…/feature/checkout-redesign) instead of
// trailing characters. Returns the table for chaining.
func (t *Table) SetPathColumn(index int) *Table {
	t.pathCol = index
	t.fitPath = true
	return t
}

// Render writes the aligned table with its header to w.
func (t *Table) Render(w io.Writer) {
	if len(t.rows) == 0 && len(t.headers) == 0 {
		return
	}
	widths := make([]int, len(t.headers))
	for i, h := range t.headers {
		widths[i] = Width(h)
	}
	for _, row := range t.rows {
		for i, c := range row {
			if i >= len(widths) {
				continue
			}
			if w := Width(c); w > widths[i] {
				widths[i] = w
			}
		}
	}
	widths, truncCol, truncLeft := t.fitWidths(widths)
	// Header
	for i, h := range t.headers {
		writeCell(w, Bold(h), widths[i])
		if i < len(t.headers)-1 {
			_, _ = fmt.Fprint(w, t.gap)
		}
	}
	_, _ = fmt.Fprintln(w)
	// Separator (dim)
	for i, wi := range widths {
		_, _ = fmt.Fprint(w, Dim(strings.Repeat("─", wi)))
		if i < len(widths)-1 {
			_, _ = fmt.Fprint(w, t.gap)
		}
	}
	_, _ = fmt.Fprintln(w)
	// Body
	for _, row := range t.rows {
		for i, cell := range row {
			if i >= len(widths) {
				continue
			}
			if i == truncCol {
				if truncLeft {
					cell = shortenPathLeft(cell, widths[i])
				} else {
					cell = Truncate(cell, widths[i])
				}
			}
			writeCell(w, cell, widths[i])
			if i < len(row)-1 && i < len(widths)-1 {
				_, _ = fmt.Fprint(w, t.gap)
			}
		}
		_, _ = fmt.Fprintln(w)
	}
}

// fitWidths applies the SetWidth budget: shrink the marked path
// column or the last column to the leftover room and mark it
// truncatable. Other columns keep natural widths — their content is
// bounded (ids, phases, durations).
func (t *Table) fitWidths(widths []int) ([]int, int, bool) {
	if t.maxWidth <= 0 || len(widths) == 0 {
		return widths, -1, false
	}
	if t.fitPath && t.pathCol >= 0 && t.pathCol < len(widths) {
		gaps := len(t.gap) * (len(widths) - 1)
		fixed := 0
		for i, wi := range widths {
			if i != t.pathCol {
				fixed += wi
			}
		}
		avail := t.maxWidth - gaps - fixed
		avail = max(avail, 4)
		if avail < widths[t.pathCol] {
			widths[t.pathCol] = avail
			return widths, t.pathCol, true
		}
		return widths, -1, false
	}
	truncCol := -1
	if len(widths) > 1 {
		gaps := len(t.gap) * (len(widths) - 1)
		fixed := 0
		for _, wi := range widths[:len(widths)-1] {
			fixed += wi
		}
		last := t.maxWidth - gaps - fixed
		last = max(last, 4) // always room for the ellipsis marker
		if last < widths[len(widths)-1] {
			widths[len(widths)-1] = last
			truncCol = len(widths) - 1
		}
	}
	return widths, truncCol, false
}

// shortenPathLeft fits path into w columns by dropping leading path
// components when a slash boundary allows it, else by cutting from the
// left; the result always starts with an ellipsis when shortened.
func shortenPathLeft(path string, w int) string {
	if Width(path) <= w {
		return path
	}
	if w <= 1 {
		return "…"
	}
	for i := range len(path) {
		if path[i] != '/' {
			continue
		}
		if 1+Width(path[i:]) <= w {
			return "…" + path[i:]
		}
	}
	return TruncateLeft(path, w)
}

// writeCell prints cell followed by enough trailing spaces to fill
// the column width. Padding is computed against the ANSI-stripped
// width so colored cells don't drift.
func writeCell(w io.Writer, cell string, width int) {
	_, _ = fmt.Fprint(w, cell)
	pad := width - Width(cell)
	if pad > 0 {
		_, _ = fmt.Fprint(w, strings.Repeat(" ", pad))
	}
}

// RenderTSV writes one line per row to w, its cells unstyled and
// separated by tabs, without the header.
func (t *Table) RenderTSV(w io.Writer) {
	for _, row := range t.rows {
		cells := make([]string, len(row))
		for i, c := range row {
			cells[i] = tsvCell(c)
		}
		_, _ = fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
}

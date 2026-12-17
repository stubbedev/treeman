package store

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/stubbedev/treeman/pkg/cliout"
)

// The event-log rows in their documented wire shapes (pkg/cliout),
// shared by the CLI's --json and the MCP tools: snake_case keys,
// nullable columns flattened to null-or-value, times as cliout.Time and
// the payload inlined as a raw JSON value.

func nullInt64(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func nullTime(n sql.NullInt64) *cliout.Time {
	if !n.Valid {
		return nil
	}
	t := cliout.At(time.UnixMilli(n.Int64))
	return &t
}

// payloadValue decodes a payload_json string into the JSON value it
// represents, so it inlines as a raw object/array/scalar rather than a
// double-encoded string. payload_json defaults to '{}' but rows written
// by older versions may hold anything; non-JSON content stays the
// quoted string it is.
func payloadValue(s string) any {
	if s != "" && json.Valid([]byte(s)) {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err == nil {
			return v
		}
	}
	return s
}

// JSON renders an Event in its wire shape.
func (e Event) JSON() cliout.Event {
	return cliout.Event{
		ID:             e.ID,
		At:             cliout.At(time.UnixMilli(e.Ts)),
		Level:          e.Level,
		EventType:      e.EventType,
		Phase:          cliout.String(e.Phase),
		Message:        cliout.String(e.Message),
		Payload:        payloadValue(e.PayloadJSON),
		DurationMs:     nullInt64(e.DurationMs),
		RepoID:         nullInt64(e.RepoID),
		WorktreeID:     nullInt64(e.WorktreeID),
		WorktreeSlug:   cliout.String(e.WorktreeSlug),
		WorktreeBranch: cliout.String(e.WorktreeBranch),
		WorktreePath:   cliout.String(e.WorktreePath),
	}
}

// EventsJSON converts a slice of Events to their wire shape.
func EventsJSON(es []Event) []cliout.Event {
	out := make([]cliout.Event, len(es))
	for i, e := range es {
		out[i] = e.JSON()
	}
	return out
}

// JSON renders a HookRun in its wire shape.
func (h HookRun) JSON() cliout.HookRun {
	var duration *int64
	if h.FinishedAt.Valid {
		d := h.FinishedAt.Int64 - h.StartedAt
		duration = &d
	}
	return cliout.HookRun{
		ID:           h.ID,
		WorktreeID:   h.WorktreeID,
		WorktreeSlug: cliout.String(h.WorktreeSlug),
		Phase:        h.Phase,
		Group:        h.GroupIdx,
		Command:      cliout.String(h.Command),
		StartedAt:    cliout.At(time.UnixMilli(h.StartedAt)),
		FinishedAt:   nullTime(h.FinishedAt),
		DurationMs:   duration,
		ExitCode:     nullInt64(h.ExitCode),
		StdoutTail:   cliout.String(h.StdoutTail),
		StderrTail:   cliout.String(h.StderrTail),
	}
}

// HookRunsJSON converts a slice of HookRuns to their wire shape.
func HookRunsJSON(hs []HookRun) []cliout.HookRun {
	out := make([]cliout.HookRun, len(hs))
	for i, h := range hs {
		out[i] = h.JSON()
	}
	return out
}

// JSON renders a HookLogChunk in its wire shape, its body as a UTF-8
// string (the default []byte encoding would base64 it).
func (c HookLogChunk) JSON() cliout.HookLogChunk {
	return cliout.HookLogChunk{
		ID:        c.ID,
		HookRunID: c.HookRunID,
		At:        cliout.At(time.UnixMilli(c.Ts)),
		Stream:    c.Stream,
		Body:      string(c.Body),
	}
}

// HookLogChunksJSON converts a slice of HookLogChunks to their wire
// shape.
func HookLogChunksJSON(cs []HookLogChunk) []cliout.HookLogChunk {
	out := make([]cliout.HookLogChunk, len(cs))
	for i, c := range cs {
		out[i] = c.JSON()
	}
	return out
}

package store

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/stubbedev/treeman/pkg/cli_out"
)

// The event-log rows in their documented wire shapes (pkg/cli_out),
// shared by the CLI's --json and the MCP tools: snake_case keys,
// nullable columns flattened to null-or-value, times as cli_out.Time and
// the payload inlined as a raw JSON value.

func nullInt64(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func nullTime(n sql.NullInt64) *cli_out.Time {
	if !n.Valid {
		return nil
	}
	t := cli_out.At(time.UnixMilli(n.Int64))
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
func (e Event) JSON() cli_out.Event {
	return cli_out.Event{
		ID:             e.ID,
		At:             cli_out.At(time.UnixMilli(e.Ts)),
		Level:          e.Level,
		EventType:      e.EventType,
		Phase:          cli_out.String(e.Phase),
		Message:        cli_out.String(e.Message),
		Payload:        payloadValue(e.PayloadJSON),
		DurationMs:     nullInt64(e.DurationMs),
		RepoID:         nullInt64(e.RepoID),
		WorktreeID:     nullInt64(e.WorktreeID),
		WorktreeSlug:   cli_out.String(e.WorktreeSlug),
		WorktreeBranch: cli_out.String(e.WorktreeBranch),
		WorktreePath:   cli_out.String(e.WorktreePath),
	}
}

// EventsJSON converts a slice of Events to their wire shape.
func EventsJSON(es []Event) []cli_out.Event {
	out := make([]cli_out.Event, len(es))
	for i, e := range es {
		out[i] = e.JSON()
	}
	return out
}

// JSON renders a HookRun in its wire shape.
func (h HookRun) JSON() cli_out.HookRun {
	var duration *int64
	if h.FinishedAt.Valid {
		d := h.FinishedAt.Int64 - h.StartedAt
		duration = &d
	}
	return cli_out.HookRun{
		ID:           h.ID,
		WorktreeID:   h.WorktreeID,
		WorktreeSlug: cli_out.String(h.WorktreeSlug),
		Phase:        h.Phase,
		Group:        h.GroupIdx,
		Command:      cli_out.String(h.Command),
		StartedAt:    cli_out.At(time.UnixMilli(h.StartedAt)),
		FinishedAt:   nullTime(h.FinishedAt),
		DurationMs:   duration,
		ExitCode:     nullInt64(h.ExitCode),
		StdoutTail:   cli_out.String(h.StdoutTail),
		StderrTail:   cli_out.String(h.StderrTail),
	}
}

// HookRunsJSON converts a slice of HookRuns to their wire shape.
func HookRunsJSON(hs []HookRun) []cli_out.HookRun {
	out := make([]cli_out.HookRun, len(hs))
	for i, h := range hs {
		out[i] = h.JSON()
	}
	return out
}

// JSON renders a HookLogChunk in its wire shape, its body as a UTF-8
// string (the default []byte encoding would base64 it).
func (c HookLogChunk) JSON() cli_out.HookLogChunk {
	return cli_out.HookLogChunk{
		ID:        c.ID,
		HookRunID: c.HookRunID,
		At:        cli_out.At(time.UnixMilli(c.Ts)),
		Stream:    c.Stream,
		Body:      string(c.Body),
	}
}

// HookLogChunksJSON converts a slice of HookLogChunks to their wire
// shape.
func HookLogChunksJSON(cs []HookLogChunk) []cli_out.HookLogChunk {
	out := make([]cli_out.HookLogChunk, len(cs))
	for i, c := range cs {
		out[i] = c.JSON()
	}
	return out
}

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/peter-trerotola/montitaur/internal/config"
	"github.com/peter-trerotola/montitaur/internal/event"
)

// Tool names, which are part of the server's contract with an agent.
const (
	ToolWatchStart  = "watch_start"
	ToolWatchResult = "watch_result"
	ToolWatchCancel = "watch_cancel"
	ToolWatchList   = "watch_list"
)

// tool is one entry of tools/list.
type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// object builds a JSON Schema object node. Additional properties are refused
// so that a misspelled argument is reported by the client rather than
// silently ignored here.
func object(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}

func toolsList() map[string]any {
	return map[string]any{"tools": []tool{
		{
			Name: ToolWatchStart,
			Description: "Start waiting for something to happen and return immediately with a watch id. " +
				"The config argument is either one inline condition object (source plus its target and " +
				"matchers, as in a montitaur configuration file) or a whole configuration document with " +
				"a top-level \"conditions\" map. A JSON string is accepted as the raw document body.",
			InputSchema: object(map[string]any{
				"config": map[string]any{
					"type": []string{"object", "string"},
					"description": "An inline condition object, a full configuration document, " +
						"or the document body as a JSON or YAML string.",
				},
				"timeout": map[string]any{
					"type": "string",
					"description": "Give up after this long, as a Go duration such as \"30s\" or \"2m30s\". " +
						"Overrides the document's own timeout; omit to wait forever.",
				},
			}, "config"),
		},
		{
			Name: ToolWatchResult,
			Description: "Report a watch's status. A finished watch reports its exit code, its reason and " +
				"the match events it produced (at most the last " + strconv.Itoa(maxKeptEvents) + "). " +
				"With wait=true the call blocks until the watch finishes.",
			InputSchema: object(map[string]any{
				"watch_id": map[string]any{
					"type":        "string",
					"description": "The id returned by watch_start.",
				},
				"wait": map[string]any{
					"type":        "boolean",
					"description": "Block until the watch finishes instead of reporting that it is still running.",
					"default":     false,
				},
			}, "watch_id"),
		},
		{
			Name:        ToolWatchCancel,
			Description: "Cancel a running watch and report how it ended.",
			InputSchema: object(map[string]any{
				"watch_id": map[string]any{
					"type":        "string",
					"description": "The id returned by watch_start.",
				},
			}, "watch_id"),
		},
		{
			Name:        ToolWatchList,
			Description: "List every watch this session started, with its status.",
			InputSchema: object(map[string]any{}),
		},
	}}
}

// toolResult is the tools/call result shape: human-readable content plus the
// same value structured, so a client can use either.
type toolResult struct {
	Content           []contentBlock `json:"content"`
	StructuredContent any            `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func okResult(v any) toolResult {
	text, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return failResult("encode result: " + err.Error())
	}
	return toolResult{
		Content:           []contentBlock{{Type: "text", Text: string(text)}},
		StructuredContent: v,
	}
}

// failResult reports a failure of the tool's own work — an unresolvable
// credential, an unknown watch id — which MCP carries in the result rather
// than as a protocol error, so the model can read it and try something else.
func failResult(msg string) toolResult {
	return toolResult{Content: []contentBlock{{Type: "text", Text: msg}}, IsError: true}
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *Server) callTool(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var p callParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errorf(codeInvalidParams, "invalid tools/call params: "+err.Error())
		}
	}
	switch p.Name {
	case ToolWatchStart:
		return s.watchStart(ctx, p.Arguments)
	case ToolWatchResult:
		return s.watchResult(ctx, p.Arguments)
	case ToolWatchCancel:
		return s.watchCancel(ctx, p.Arguments)
	case ToolWatchList:
		return okResult(s.watchList()), nil
	case "":
		return nil, errorf(codeInvalidParams, "tools/call needs a tool name")
	}
	return nil, errorf(codeInvalidParams, "unknown tool "+p.Name)
}

type startArgs struct {
	Config  json.RawMessage `json:"config"`
	Timeout string          `json:"timeout"`
}

func (s *Server) watchStart(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var a startArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return nil, errorf(codeInvalidParams, err.Error())
	}
	if len(a.Config) == 0 {
		return failResult("watch_start needs a config argument"), nil
	}

	f, err := parseConfig(a.Config)
	if err != nil {
		return failResult(err.Error()), nil
	}
	if a.Timeout != "" {
		d, terr := parseTimeout(a.Timeout)
		if terr != nil {
			return failResult(terr.Error()), nil
		}
		f.Defaults.Timeout = d
	}

	w := s.startWatch(ctx, f)
	return okResult(map[string]any{"watch_id": w.id}), nil
}

type resultArgs struct {
	WatchID string `json:"watch_id"`
	Wait    bool   `json:"wait"`
}

func (s *Server) watchResult(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var a resultArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return nil, errorf(codeInvalidParams, err.Error())
	}
	w, ok := s.reg.get(a.WatchID)
	if !ok {
		return failResult("unknown watch " + strconv.Quote(a.WatchID)), nil
	}

	if a.Wait {
		select {
		case <-w.done:
		case <-ctx.Done():
			// The session is over, so there is nobody left to wait
			// for; report what the run had done by then.
			return okResult(runningReport(w)), nil
		}
	}
	if w.status() == statusRunning {
		return okResult(runningReport(w)), nil
	}
	return okResult(doneReport(w)), nil
}

func runningReport(w *watch) map[string]any {
	return map[string]any{
		"watch_id":      w.id,
		"status":        statusRunning,
		"events_so_far": w.sink.count(),
	}
}

func doneReport(w *watch) map[string]any {
	code, reason := w.outcome()
	events, total := w.sink.snapshot()
	if events == nil {
		events = []event.Event{}
	}
	return map[string]any{
		"watch_id":    w.id,
		"status":      statusDone,
		"exit_code":   code,
		"reason":      reason,
		"events":      events,
		"event_count": total,
	}
}

type cancelArgs struct {
	WatchID string `json:"watch_id"`
}

func (s *Server) watchCancel(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var a cancelArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return nil, errorf(codeInvalidParams, err.Error())
	}
	w, ok := s.reg.get(a.WatchID)
	if !ok {
		return failResult("unknown watch " + strconv.Quote(a.WatchID)), nil
	}

	w.cancel()
	select {
	case <-w.done:
		return okResult(doneReport(w)), nil
	case <-ctx.Done():
		return okResult(runningReport(w)), nil
	}
}

func (s *Server) watchList() map[string]any {
	all := s.reg.list()
	out := make([]map[string]any, 0, len(all))
	for _, w := range all {
		entry := map[string]any{
			"watch_id": w.id,
			"status":   w.status(),
			"events":   w.sink.count(),
		}
		if w.status() == statusDone {
			code, reason := w.outcome()
			entry["exit_code"] = code
			entry["reason"] = reason
		}
		out = append(out, entry)
	}
	return map[string]any{"watches": out}
}

// unmarshalArgs decodes a tool's arguments, refusing a field the tool does not
// declare so that a misspelling is reported rather than ignored.
func unmarshalArgs(raw json.RawMessage, into any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	return nil
}

// parseTimeout reads the timeout argument with the configuration package's own
// duration parser, so that "30s" and a bare number mean the same thing here as
// in a document.
func parseTimeout(s string) (config.Duration, error) {
	var d config.Duration
	if err := json.Unmarshal([]byte(strconv.Quote(s)), &d); err != nil {
		return 0, fmt.Errorf("timeout %q: %w", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("timeout %q: must not be negative", s)
	}
	return d, nil
}

// parseConfig turns the config argument into a validated document.
//
// Three spellings are accepted, in order of how often an agent will reach for
// them: one inline condition object, which is wrapped into a single-condition
// document; a whole document object; and the raw document body as a string,
// which is the escape hatch for YAML. Every spelling ends up in
// [config.Parse], so the MCP surface and the CLI validate identically.
func parseConfig(raw json.RawMessage) (*config.File, error) {
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		f, perr := config.Parse([]byte(asString))
		if perr != nil {
			return nil, fmt.Errorf("config: %w", perr)
		}
		return f, nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("config: want an object or a document string: %w", err)
	}
	if _, whole := fields["conditions"]; !whole {
		wrapped, err := json.Marshal(map[string]any{
			"version":    config.Version,
			"conditions": map[string]json.RawMessage{"default": raw},
		})
		if err != nil {
			return nil, fmt.Errorf("config: %w", err)
		}
		raw = wrapped
	}
	f, err := config.ParseAs(raw, config.FormatJSON)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return f, nil
}

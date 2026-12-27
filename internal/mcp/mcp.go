// Package mcp implements the stateless Streamable HTTP MCP surface: every
// POST is self-contained, no session id, no server-side conversation state.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"notes/internal/store"
)

const Version = "0.1.0"

type Handler struct {
	Store *store.Store
}

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Handle returns nil for notifications: the HTTP layer answers 202.
func (h *Handler) Handle(ctx context.Context, client *store.Client, req *Request) *Response {
	if req.JSONRPC != "2.0" {
		return rpcErr(req.ID, -32600, "invalid jsonrpc version")
	}
	if len(req.ID) == 0 {
		// notification: initialized, cancelled, roots/list_changed...
		return nil
	}
	switch req.Method {
	case "initialize":
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: h.initialize(req.Params)}
	case "ping":
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": tools()}}
	case "tools/call":
		return h.callTool(client, req)
	case "resources/list":
		res, err := h.resources()
		if err != nil {
			return rpcErr(req.ID, -32603, err.Error())
		}
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"resources": res}}
	case "resources/read":
		return h.readResource(req)
	case "resources/templates/list":
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"resourceTemplates": []any{
			map[string]any{
				"uriTemplate": "notes://project/{name}",
				"name":        "project memory",
				"description": "all kv rows of one project",
				"mimeType":    "text/plain",
			},
		}}}
	default:
		return rpcErr(req.ID, -32601, "method not found: "+req.Method)
	}
}

// ProtocolVersion is the only MCP revision this server implements. Clients
// must be told exactly this: echoing a version the server does not implement
// makes the client believe in capabilities that are not there.
const ProtocolVersion = "2025-06-18"

func (h *Handler) initialize(params json.RawMessage) map[string]any {
	version := ProtocolVersion
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	// The client's proposal is accepted only if it is the supported revision;
	// anything else gets the supported one back, and the client decides
	// whether it can continue.
	if json.Unmarshal(params, &p) == nil && p.ProtocolVersion == ProtocolVersion {
		version = p.ProtocolVersion
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities": map[string]any{
			"tools":     map[string]any{"listChanged": false},
			"resources": map[string]any{"subscribe": false, "listChanged": false},
		},
		"serverInfo":   map[string]any{"name": "notes", "version": Version},
		"instructions": Instructions,
	}
}

const Instructions = `notes — the owner's personal memory. This is the only place their facts,
projects, threads and lists live; there are no files or memory outside this server.

BEFORE a question like "how/where/what happened": call recall (query in your own words, not a quote).
Before a project task: read the notes://project/<name> resource in full; it is ~15 lines.

AFTER learning a durable fact: remember_fact (subject 1-3 words, text <=200).
A raw thought without shape: dump (<=8 KB); the gardener will distill it. Do not invent a type.
A note or thread: thread_append; a heading ending in "?" becomes an open question.
For a thread, title is the name and subject is an optional 1-3 word facet.
Typo in a block: block_edit; extra block: block_delete. Rename or close a thread:
revise (slug does not change).
To see what exists: browse (type/subject/project/dates); that is not search.
Event date: occurred_at via revise; recall since/until filter by it.
Lists (films, people, wishlist): list_add, change state with list_set, read with list_items.
Links between records: link; unlink to remove one.
Weekly review: undistilled dumps, duplicates and old questions live there.

Writing rules:
- project_set only accepts keys run, deploy, secrets, access, urls, gotchas, never.
  Prefer a pointer for secrets ("sops ops/secrets.enc.yaml"); the database is not encrypted and the server allows secrets by default.
- revise requires the current rev; 409 means "re-read via get and retry".
- forget is a soft delete (status=dead); nothing is physically erased.
- Duplicate: remember_fact returns similar records itself; do not create a second one manually.

recall response: id, anchor, project (~ = personal), score, channel. Too few results — broaden the query,
do not sweep k. The project filter cuts results: the end of the answer says "more: N outside <project>".`

func rpcErr(id json.RawMessage, code int, msg string) *Response {
	return &Response{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: msg}}
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callResult struct {
	Content []content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

func text(s string) *callResult { return &callResult{Content: []content{{Type: "text", Text: s}}} }
func fail(s string) *callResult {
	return &callResult{Content: []content{{Type: "text", Text: s}}, IsError: true}
}

func (h *Handler) callTool(client *store.Client, req *Request) *Response {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return rpcErr(req.ID, -32602, "invalid params: "+err.Error())
	}
	if p.Name == "" {
		return rpcErr(req.ID, -32602, "tool name is required")
	}
	if client.Scope != "write" && isWriteTool(p.Name) {
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: fail("this token is read-only")}
	}
	res, err := h.dispatch(client, p.Name, p.Arguments)
	var inv *store.Invalid
	switch {
	case err == nil:
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: res}
	case errors.As(err, &inv):
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: fail(err.Error())}
	case errors.Is(err, store.ErrNotFound):
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: fail("not found: nothing matches that id or name")}
	case errors.Is(err, store.ErrConflict):
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: fail("409: rev is stale; call get, then revise with the current rev")}
	default:
		return rpcErr(req.ID, -32603, "internal: "+err.Error())
	}
}

func isWriteTool(name string) bool {
	switch name {
	case "dump", "remember_fact", "project_set", "revise", "forget", "thread_append", "list_add", "list_set", "link",
		"block_edit", "block_delete", "unlink":
		return true
	}
	return false
}

func decodeArgs(data []byte, dst any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return &store.Invalid{Msg: "arguments: " + err.Error()}
	}
	return nil
}

func (h *Handler) dispatch(client *store.Client, name string, raw json.RawMessage) (*callResult, error) {
	switch name {
	case "dump":
		var a struct {
			Text    string  `json:"text"`
			Project *string `json:"project"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		id, err := h.Store.Dump(a.Text, h.project(a.Project, client), client.ID)
		if err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("capture #%d recorded; the gardener will distill it asynchronously", id)), nil

	case "remember_fact":
		var a struct {
			Subject string  `json:"subject"`
			Text    string  `json:"text"`
			Project *string `json:"project"`
			Rank    int     `json:"rank"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		r, err := h.Store.RememberFact(a.Subject, a.Text, h.project(a.Project, client), a.Rank, client.ID)
		if err != nil {
			return nil, err
		}
		out := fmt.Sprintf("%s %s · rev %d", r.Record.ID, r.Record.Slug, r.Record.Rev)
		if s := store.SimilarText(r.Similar); s != "" {
			out += "\n" + s
		}
		return text(out), nil

	case "project_set":
		var a struct {
			Project *string `json:"project"`
			Key     string  `json:"key"`
			Value   string  `json:"value"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		project := ""
		if a.Project != nil {
			project = *a.Project
		}
		if project == "" {
			project = client.DefaultProject
		}
		if project == "" {
			return nil, &store.Invalid{Msg: "project is required (or set default_project on the token)"}
		}
		rec, changed, err := h.Store.ProjectSet(project, a.Key, a.Value, client.ID)
		if err != nil {
			return nil, err
		}
		verb := "unchanged"
		if changed {
			verb = "written"
		}
		return text(fmt.Sprintf("%s %s · %s: %s · rev %d", rec.ID, rec.Title, a.Key, verb, rec.Rev)), nil

	case "recall":
		var a struct {
			Query   string  `json:"query"`
			Type    *string `json:"type"`
			Project *string `json:"project"`
			State   *string `json:"state"`
			Since   *string `json:"since"`
			Until   *string `json:"until"`
			K       int     `json:"k"`
			Budget  int     `json:"budget"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		q := store.RecallQuery{
			Query:          a.Query,
			K:              a.K,
			Budget:         a.Budget,
			ClientID:       client.ID,
			DefaultProject: client.DefaultProject,
		}
		if a.Type != nil {
			q.Type = *a.Type
		}
		if a.Project != nil {
			q.Project = *a.Project
		}
		if a.State != nil {
			q.Status = *a.State
		}
		if a.Since != nil {
			since, err := store.ParseSince(*a.Since, time.Now())
			if err != nil {
				return nil, err
			}
			q.Since = since
		}
		if a.Until != nil {
			until, err := store.ParseUntil(*a.Until)
			if err != nil {
				return nil, err
			}
			q.Until = until
		}
		r, err := h.Store.Recall(q)
		if err != nil {
			return nil, err
		}
		return text(r.Text()), nil

	case "get":
		var a struct {
			ID      string `json:"id"`
			Expand  bool   `json:"expand"`
			FromOrd int    `json:"from_ord"`
			Limit   int    `json:"limit"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		v, err := h.Store.GetRange(a.ID, a.Expand, a.FromOrd, a.Limit)
		if err != nil {
			return nil, err
		}
		return text(store.RenderView(v)), nil

	case "revise":
		var a struct {
			ID     string          `json:"id"`
			Rev    int             `json:"rev"`
			Patch  json.RawMessage `json:"patch"`
			Reason string          `json:"reason"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		rec, err := h.Store.Revise(a.ID, a.Rev, a.Patch, a.Reason, client.ID)
		if err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("%s · rev %d", rec.ID, rec.Rev)), nil

	case "forget":
		var a struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		rec, err := h.Store.Forget(a.ID, a.Reason, client.ID)
		if err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("%s · dead (rev %d)", rec.ID, rec.Rev)), nil

	case "thread_append":
		var a struct {
			Thread  string  `json:"thread"`
			Heading string  `json:"heading"`
			Text    string  `json:"text"`
			Project *string `json:"project"`
			Subject *string `json:"subject"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		subject := ""
		if a.Subject != nil {
			subject = *a.Subject
		}
		// No fallback to the token's default project: a thread lands in a
		// project only when the caller says so, otherwise it is personal.
		project := ""
		if a.Project != nil {
			project = *a.Project
		}
		res, err := h.Store.ThreadAppend(a.Thread, a.Heading, a.Text, project, subject, client.ID)
		if err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("%s · %s · rev %d", res.Block.ID, res.Record.Slug, res.Record.Rev)), nil

	case "list_add":
		var a struct {
			List    string         `json:"list"`
			Title   string         `json:"title"`
			State   string         `json:"state"`
			Rating  int            `json:"rating"`
			Note    string         `json:"note"`
			Project string         `json:"project"`
			Attrs   map[string]any `json:"attrs"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		item, created, err := h.Store.ListAdd(a.List, a.Title, a.State, a.Rating, a.Note, a.Project, a.Attrs, client.ID)
		if err != nil {
			return nil, err
		}
		if !created {
			return text(fmt.Sprintf("%s is already in the list: %s", item.ID, item.Title)), nil
		}
		return text(fmt.Sprintf("%s · %s · %s", item.ID, item.Title, item.State)), nil

	case "list_set":
		var a struct {
			Item   string  `json:"item"`
			Title  *string `json:"title"`
			State  *string `json:"state"`
			Rating *int    `json:"rating"`
			Note   *string `json:"note"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		item, err := h.Store.ListSet(a.Item, a.Title, a.State, a.Rating, a.Note, client.ID)
		if err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("%s · %s · %s", item.ID, item.Title, item.State)), nil

	case "link":
		var a struct {
			Src  string `json:"src"`
			Dst  string `json:"dst"`
			Kind string `json:"kind"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		l, err := h.Store.Link(a.Src, a.Dst, a.Kind, client.ID)
		if err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("%s -[%s]-> %s", l.Src, l.Kind, l.Dst)), nil

	case "block_edit":
		var a struct {
			Record string `json:"record"`
			Ord    int    `json:"ord"`
			Text   string `json:"text"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		b, err := h.Store.BlockEdit(a.Record, a.Ord, a.Text, client.ID)
		if err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("%s · edited", b.ID)), nil

	case "block_delete":
		var a struct {
			Record string `json:"record"`
			Ord    int    `json:"ord"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		if err := h.Store.BlockDelete(a.Record, a.Ord, client.ID); err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("%s · block %d deleted", a.Record, a.Ord)), nil

	case "browse":
		var a struct {
			Type    string `json:"type"`
			Subject string `json:"subject"`
			Project string `json:"project"`
			State   string `json:"state"`
			Since   string `json:"since"`
			Until   string `json:"until"`
			Limit   int    `json:"limit"`
			Offset  int    `json:"offset"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		since, err := store.ParseSince(a.Since, time.Now())
		if err != nil {
			return nil, err
		}
		until, err := store.ParseUntil(a.Until)
		if err != nil {
			return nil, err
		}
		out, err := h.Store.BrowseText(store.BrowseQuery{
			Type: a.Type, Subject: a.Subject, Project: a.Project, Status: a.State,
			Since: since, Until: until, Limit: a.Limit, Offset: a.Offset,
		})
		if err != nil {
			return nil, err
		}
		return text(out), nil

	case "list_items":
		var a struct {
			List  string `json:"list"`
			State string `json:"state"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		items, err := h.Store.ListItemsByName(a.List, a.State)
		if err != nil {
			return nil, err
		}
		rec, err := h.Store.ListByName(a.List)
		if err != nil {
			return nil, err
		}
		var b strings.Builder
		project := rec.Project
		if project == "" {
			project = "~"
		}
		fmt.Fprintf(&b, "%s  %s  %s\n", rec.ID, rec.Title, project)
		for _, it := range items {
			extra := ""
			if it.Rating > 0 {
				extra += fmt.Sprintf(" %d/10", it.Rating)
			}
			if it.Note != "" {
				extra += "  " + it.Note
			}
			fmt.Fprintf(&b, "%s  %-8s %s%s\n", it.ID, it.State, it.Title, extra)
		}
		if len(items) == 0 {
			b.WriteString("empty\n")
		}
		return text(b.String()), nil

	case "unlink":
		var a struct {
			Src  string `json:"src"`
			Dst  string `json:"dst"`
			Kind string `json:"kind"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		if err := h.Store.Unlink(a.Src, a.Dst, a.Kind, client.ID); err != nil {
			return nil, err
		}
		return text(fmt.Sprintf("%s -/-> %s", a.Src, a.Dst)), nil

	case "review":
		var a struct {
			Limit int `json:"limit"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		out, err := h.Store.Review(a.Limit)
		if err != nil {
			return nil, err
		}
		return text(out), nil

	case "eval":
		var a struct {
			Action   string `json:"action"`
			Query    string `json:"query"`
			Tier     string `json:"tier"`
			Expected string `json:"expected"`
		}
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		out, err := h.Store.Eval(a.Action, a.Query, a.Tier, a.Expected)
		if err != nil {
			return nil, err
		}
		return text(out), nil

	}
	return nil, &store.Invalid{Msg: "unknown tool: " + name}
}

func (h *Handler) project(arg *string, client *store.Client) string {
	if arg != nil && *arg != "" {
		return *arg
	}
	return client.DefaultProject
}

func (h *Handler) resources() ([]map[string]any, error) {
	out := []map[string]any{
		{"uri": "notes://schema", "name": "schema", "description": "canonical form of records and tools", "mimeType": "text/plain"},
		{"uri": "notes://index", "name": "index", "description": "projects, threads, lists, inbox count", "mimeType": "text/plain"},
	}
	projects, err := h.Store.Projects()
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		out = append(out, map[string]any{
			"uri":         "notes://project/" + url.PathEscape(p),
			"name":        "project " + p,
			"description": "operational memory of " + p + " (kv)",
			"mimeType":    "text/plain",
		})
	}
	return out, nil
}

func (h *Handler) readResource(req *Request) *Response {
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return rpcErr(req.ID, -32602, "invalid params: "+err.Error())
	}
	var body string
	switch {
	case p.URI == "notes://schema":
		body = store.SchemaDoc
	case p.URI == "notes://index":
		idx, err := h.Store.Index()
		if err != nil {
			return rpcErr(req.ID, -32603, err.Error())
		}
		body = idx
	case strings.HasPrefix(p.URI, "notes://project/"):
		name, err := url.PathUnescape(strings.TrimPrefix(p.URI, "notes://project/"))
		if err != nil || name == "" {
			return rpcErr(req.ID, -32602, "bad project uri")
		}
		kv, err := h.Store.ProjectKV(name)
		if errors.Is(err, store.ErrNotFound) {
			return rpcErr(req.ID, -32602, "no such project: "+name)
		}
		if err != nil {
			return rpcErr(req.ID, -32603, err.Error())
		}
		var b strings.Builder
		for _, row := range kv {
			fmt.Fprintf(&b, "%s: %s\n", row.Key, row.Value)
		}
		body = b.String()
	default:
		return rpcErr(req.ID, -32602, "unknown resource: "+p.URI)
	}
	return &Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
		"contents": []map[string]any{{"uri": p.URI, "mimeType": "text/plain", "text": body}},
	}}
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
func enum(vals ...string) map[string]any {
	return map[string]any{"type": "string", "enum": vals}
}

func tools() []map[string]any {
	return []map[string]any{
		{
			"name": "recall",
			"description": "Search memory. Call before asking the user anything they may have told you before. " +
				"Returns blocks: id, anchor, project (~ = personal), score, channel, text. " +
				"Default searches everything; project=X is a hard filter and reports what it cut.",
			"inputSchema": schema(map[string]any{
				"query":   str("what to find, in your own words"),
				"type":    enum("fact", "thread", "project", "list"),
				"project": str("hard filter by project; omit to search everything"),
				"state":   enum("live", "open", "done", "dead"),
				"since":   str("unix seconds or a duration like 7d (by event date)"),
				"until":   str("unix seconds or YYYY-MM-DD, upper bound"),
				"k":       num("max results, default 8, max 50"),
				"budget":  num("answer budget in tokens, default 1200"),
			}, "query"),
		},
		{
			"name":        "dump",
			"description": "Write a raw thought with zero form. Nothing is classified now; the gardener distills it later. Max 8 KB. Secrets are allowed unless NOTES_SECRETS=reject; prefer a pointer.",
			"inputSchema": schema(map[string]any{
				"text":    str("the thought, verbatim"),
				"project": str("optional project hint"),
			}, "text"),
		},
		{
			"name":        "remember_fact",
			"description": "Store one durable fact: subject (1-3 words) + text (<=200). Returns the three nearest existing facts so you notice duplicates.",
			"inputSchema": schema(map[string]any{
				"subject": str("1-3 words, the anchor you will search by"),
				"text":    str("the fact, <=200 characters"),
				"project": str("optional project; omit for personal"),
				"rank":    num("optional importance, higher sorts first on ties"),
			}, "subject", "text"),
		},
		{
			"name": "project_set",
			"description": "Set one key of a project's operational memory. Keys: run, deploy, secrets, access, urls, gotchas, never. " +
				"Value <=120 characters. A pointer to where the secret lives is still the better answer.",
			"inputSchema": schema(map[string]any{
				"project": str("project name; defaults to the token's default_project"),
				"key":     enum(store.ProjectKeys...),
				"value":   str("<=120 characters"),
			}, "key", "value"),
		},
		{
			"name":        "thread_append",
			"description": "Append one block to a thread; creates the thread if it does not exist. Append-only. A heading ending in ? is an open question.",
			"inputSchema": schema(map[string]any{
				"thread":  str("thread name or slug"),
				"heading": str("short block heading; end with ? for an open question"),
				"text":    str("block text, <=500 characters"),
				"project": str("optional project"),
				"subject": str("optional 1-3 word facet; defaults to the thread name"),
			}, "thread", "heading", "text"),
		},
		{
			"name":        "list_add",
			"description": "Add an item to a list (want by default). Duplicate titles return the existing item instead of creating a second one. A list belongs to at most one project, set on its first add; without project it stays personal. attrs is required for the people list: telegram_id plus optional aliases.",
			"inputSchema": schema(map[string]any{
				"list":    str("list name, e.g. films or people"),
				"title":   str("item title"),
				"state":   enum("want", "active", "done", "dropped"),
				"rating":  num("0-10"),
				"note":    str("<=300 characters"),
				"project": str("optional project; empty keeps the list personal"),
				"attrs":   map[string]any{"type": "object", "description": "people: {telegram_id, aliases}"},
			}, "list", "title"),
		},
		{
			"name":        "list_set",
			"description": "Change an item's state, rating or note. Done stamps the date; leaving done clears it.",
			"inputSchema": schema(map[string]any{
				"item":   str("item id from list_add or get"),
				"title":  str("new title"),
				"state":  enum("want", "active", "done", "dropped"),
				"rating": num("0-10"),
				"note":   str("<=300 characters"),
			}, "item"),
		},
		{
			"name":        "link",
			"description": "Connect two records: see-also, supersedes, contradicts, part-of, depends-on.",
			"inputSchema": schema(map[string]any{
				"src":  str("record id or slug"),
				"dst":  str("record id or slug"),
				"kind": enum("see-also", "supersedes", "contradicts", "part-of", "depends-on"),
			}, "src", "dst", "kind"),
		},
		{
			"name":        "review",
			"description": "Queue of things needing a decision: undistilled dumps, duplicate facts by subject, open questions older than 30 days.",
			"inputSchema": schema(map[string]any{
				"limit": num("max rows per section, default 20"),
			}),
		},
		{
			"name":        "eval",
			"description": "Retrieval eval on real queries. add: query + tier + expected ids; run: recall@5 per tier; suggest: misses not yet labelled.",
			"inputSchema": schema(map[string]any{
				"action":   enum("add", "run", "suggest"),
				"query":    str("for add: the query as you would type it"),
				"tier":     enum("entity", "lexical", "semantic"),
				"expected": str("for add: comma-separated record ids or slugs that must be in top-5"),
			}, "action"),
		},
		{
			"name":        "block_edit",
			"description": "Rewrite one block of a thread. The old text stays in the revision log. Use this for typos instead of resending the whole thread.",
			"inputSchema": schema(map[string]any{
				"record": str("thread id or slug"),
				"ord":    num("block ord from get"),
				"text":   str("new text, <=500 characters"),
			}, "record", "ord", "text"),
		},
		{
			"name":        "block_delete",
			"description": "Delete one block of a thread. The thread must keep at least one block; the deleted text stays in the revision log.",
			"inputSchema": schema(map[string]any{
				"record": str("thread id or slug"),
				"ord":    num("block ord from get"),
			}, "record", "ord"),
		},
		{
			"name":        "browse",
			"description": "List records by metadata, not by query: what is in a project, a subject facet, a date range. Returns ids, titles, dates and block counts, newest first.",
			"inputSchema": schema(map[string]any{
				"type":    enum("fact", "thread", "project", "list"),
				"subject": str("1-3 word facet, exact or prefix"),
				"project": str("project name"),
				"state":   enum("live", "open", "done", "dead"),
				"since":   str("unix seconds or 7d, by event date"),
				"until":   str("unix seconds or YYYY-MM-DD"),
				"limit":   num("default 20, max 100"),
				"offset":  num("pagination"),
			}),
		},
		{
			"name":        "list_items",
			"description": "Read a list by name. Dropped items are hidden unless state=dropped is passed.",
			"inputSchema": schema(map[string]any{
				"list":  str("list name"),
				"state": enum("want", "active", "done", "dropped"),
			}, "list"),
		},
		{
			"name":        "unlink",
			"description": "Remove a link between two records. Empty kind removes every edge between the pair.",
			"inputSchema": schema(map[string]any{
				"src":  str("record id or slug"),
				"dst":  str("record id or slug"),
				"kind": enum("see-also", "supersedes", "contradicts", "part-of", "depends-on"),
			}, "src", "dst"),
		},
		{
			"name":        "get",
			"description": "Read one record by id or slug: fields, blocks, and all kv rows for a project.",
			"inputSchema": schema(map[string]any{
				"id":       str("record id (f.7a2) or slug (zellij)"),
				"expand":   map[string]any{"type": "boolean", "description": "include all blocks, not just the newest"},
				"from_ord": num("first block ord, for paging a long thread"),
				"limit":    num("max blocks, 0 = all"),
			}, "id"),
		},
		{
			"name":        "revise",
			"description": "Edit a record. Requires the current rev; a stale rev returns 409. Patch: fact {subject,text,project,rank,status,occurred_at}, thread {title,subject,project,rank,status,occurred_at}, project {kv:{key:value},rank,status}. Renaming a thread keeps its slug.",
			"inputSchema": schema(map[string]any{
				"id":     str("record id or slug"),
				"rev":    num("current revision"),
				"patch":  map[string]any{"type": "object", "description": "fields to change"},
				"reason": str("why; stored in the revision log"),
			}, "id", "rev", "patch", "reason"),
		},
		{
			"name":        "forget",
			"description": "Mark a record dead. Nothing is physically deleted; the revision log keeps the reason.",
			"inputSchema": schema(map[string]any{
				"id":     str("record id or slug"),
				"reason": str("why it should not be recalled anymore"),
			}, "id", "reason"),
		},
	}
}

package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"notes/internal/store"
)

type harness struct {
	srv   *httptest.Server
	token string
	store *store.Store
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetSecretPolicy("reject")
	token, err := st.AddClient("test@laptop", "laptop", "nade-factory", "write")
	if err != nil {
		t.Fatal(err)
	}
	s := New(st, nil)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &harness{srv: srv, token: token, store: st}
}

func (h *harness) post(t *testing.T, path, token, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest("POST", h.srv.URL+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(res.Body).Decode(&m)
	return res, m
}

func TestAuth(t *testing.T) {
	h := newHarness(t)
	res, _ := h.post(t, "/mcp", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", res.StatusCode)
	}
	if res.Header.Get("WWW-Authenticate") == "" {
		t.Fatal("no WWW-Authenticate on 401")
	}
	res, _ = h.post(t, "/mcp", "nk_wrong", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d", res.StatusCode)
	}
}

func TestMCPFlow(t *testing.T) {
	h := newHarness(t)

	_, init := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	result, _ := init["result"].(map[string]any)
	if result == nil {
		t.Fatalf("initialize: %v", init)
	}
	if result["instructions"] == "" || result["instructions"] == nil {
		t.Fatal("instructions missing from initialize")
	}
	if got := result["protocolVersion"]; got != "2025-06-18" {
		t.Fatalf("protocolVersion = %v", got)
	}

	// A client proposing a newer revision must get the supported one back, not
	// an echo: the server cannot honour 2026 features.
	_, future := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":9,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	fr, _ := future["result"].(map[string]any)
	if got := fr["protocolVersion"]; got != "2025-06-18" {
		t.Fatalf("unknown revision echoed: %v", got)
	}

	_, tools := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	list := tools["result"].(map[string]any)["tools"].([]any)
	names := map[string]bool{}
	for _, raw := range list {
		names[raw.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"recall", "dump", "remember_fact", "project_set", "get", "revise", "forget",
		"thread_append", "block_edit", "block_delete", "browse", "list_add", "list_items", "link", "unlink", "review", "eval"} {
		if !names[want] {
			t.Fatalf("tool %q missing", want)
		}
	}

	_, call := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"remember_fact","arguments":{"subject":"zellij","text":"мультиплексор терминала"}}}`)
	content := call["result"].(map[string]any)
	if content["isError"] == true {
		t.Fatalf("remember_fact failed: %v", content)
	}

	_, recall := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"recall","arguments":{"query":"zellij"}}}`)
	body := recall["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(body, "zellij") {
		t.Fatalf("recall text: %q", body)
	}
	if recall["result"].(map[string]any)["isError"] == true {
		t.Fatalf("recall error: %q", body)
	}

	_, ev := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"eval","arguments":{"action":"suggest"}}}`)
	if ev["result"].(map[string]any)["isError"] == true {
		t.Fatalf("eval dispatch: %v", ev)
	}
	_, th := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"thread_append","arguments":{"thread":"brand","heading":"Шрифт?","text":"нужен гротеск с кириллицей"}}}`)
	if th["result"].(map[string]any)["isError"] == true {
		t.Fatalf("thread_append: %v", th)
	}

	_, bad := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"remember_fact","arguments":{"subject":"zellij","text":"ghp_0123456789abcdefghijklmnopqrstuv"}}}`)
	if bad["result"].(map[string]any)["isError"] != true {
		t.Fatal("secret was accepted over MCP")
	}
}

func TestProjectResource(t *testing.T) {
	h := newHarness(t)
	_, call := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"project_set","arguments":{"key":"secrets","value":"sops ops/secrets.enc.yaml"}}}`)
	if call["result"].(map[string]any)["isError"] == true {
		t.Fatalf("project_set: %v", call)
	}
	_, res := h.post(t, "/mcp", h.token, `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"notes://project/nade-factory"}}`)
	text := res["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "secrets: sops") {
		t.Fatalf("resource text: %q", text)
	}
}

func TestV1AndBodyLimit(t *testing.T) {
	h := newHarness(t)
	res, body := h.post(t, "/v1/fact", h.token, `{"subject":"zellij","text":"мультиплексор"}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("v1/fact: %d %v", res.StatusCode, body)
	}
	res, body = h.post(t, "/v1/recall", h.token, `{"query":"zellij"}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("v1/recall: %d %v", res.StatusCode, body)
	}
	hits, _ := body["hits"].([]any)
	if len(hits) == 0 {
		t.Fatalf("no hits: %v", body)
	}

	big := strings.Repeat("x", maxBody)
	res, _ = h.post(t, "/v1/dump", h.token, `{"text":"`+big+`"}`)
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d", res.StatusCode)
	}
}

func TestHealth(t *testing.T) {
	h := newHarness(t)
	res, err := http.Get(h.srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("health = %d", res.StatusCode)
	}
}

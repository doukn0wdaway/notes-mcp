package garden

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"notes/internal/store"
)

func newGardenStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func replyJSON(t *testing.T, w http.ResponseWriter, content string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]string{"content": content}}},
		"usage":   map[string]int{"prompt_tokens": 30, "completion_tokens": 10, "total_tokens": 42},
	})
}

func TestRunnerDistillsFactViaOpencodeClient(t *testing.T) {
	st := newGardenStore(t)
	existing, err := st.RememberFact("zellij", "мультиплексор терминала", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Dump("Залил конфиг zellij в ~/.config/zellij, версия 0.42", "", "test"); err != nil {
		t.Fatal(err)
	}

	var gotAuth, gotModel, gotUA, gotSession, gotUser string
	var gotFormat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotSession = r.Header.Get("x-opencode-session")
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			ResponseFormat *struct {
				Type string `json:"type"`
			} `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotModel = body.Model
		if len(body.Messages) == 2 {
			gotUser = body.Messages[1].Content
		}
		if body.ResponseFormat != nil {
			gotFormat = body.ResponseFormat.Type
		}
		replyJSON(t, w, `{"actions":[{"type":"fact","subject":"zellij config","text":"конфиг zellij лежит в ~/.config/zellij"}]}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "oc_sk_test", "")
	if c.URL() != srv.URL+"/chat/completions" {
		t.Fatalf("client URL = %q", c.URL())
	}
	runner := NewRunner(st, c, quietLog())
	res, err := runner.RunOnce(context.Background(), Options{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res.Processed != 1 || res.Distilled != 1 || res.Applied != 1 || res.Failed != 0 || res.Tokens != 42 {
		t.Fatalf("result = %+v", res)
	}
	if gotAuth != "Bearer oc_sk_test" || gotModel != DefaultModel || gotFormat != "json_object" {
		t.Fatalf("headers/model = %q %q %q", gotAuth, gotModel, gotFormat)
	}
	if gotUA != "notes-gardener/0.1" || gotSession != "notes-gardener" {
		t.Fatalf("ua/session = %q %q", gotUA, gotSession)
	}
	if !strings.Contains(gotUser, "Залил конфиг zellij") || !strings.Contains(gotUser, existing.Record.ID) {
		t.Fatalf("prompt lacks dump or context fact: %s", gotUser)
	}

	got, err := st.Recall(store.RecallQuery{Query: "zellij config", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, h := range got.Hits {
		if h.Text == "конфиг zellij лежит в ~/.config/zellij" {
			found = true
		}
	}
	if !found {
		t.Fatalf("distilled fact not recallable: %+v", got.Hits)
	}
	pending, err := st.PendingCaptures(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("capture still pending: %+v", pending)
	}
	review, err := st.Review(10)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(review, "INBOX 0") {
		t.Fatalf("review still counts inbox: %s", review)
	}
}

func TestRunnerUpdatesFactAndCreatesThreadAndList(t *testing.T) {
	st := newGardenStore(t)
	existing, err := st.RememberFact("zellij", "мультиплексор", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Dump("zellij: конфиг в ~/.config/zellij. И добавь фильм Дюна пересмотреть.", "nade-factory", "test"); err != nil {
		t.Fatal(err)
	}
	content := `{
		"actions": [
			{"type":"update_fact","id":"` + existing.Record.ID + `","text":"мультиплексор терминала, конфиг в ~/.config/zellij"},
			{"type":"thread_block","thread":"zellij setup","heading":"Где конфиг","text":"Конфиг лежит в ~/.config/zellij","subject":"zellij"},
			{"type":"list_add","list":"films","title":"Дюна","note":"пересмотреть"}
		]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		replyJSON(t, w, content)
	}))
	defer srv.Close()

	runner := NewRunner(st, NewClient(srv.URL, "key", ""), quietLog())
	res, err := runner.RunOnce(context.Background(), Options{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res.Distilled != 1 || res.Applied != 3 || res.Failed != 0 {
		t.Fatalf("result = %+v", res)
	}

	fact, err := st.Get(existing.Record.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if fact.Rev != 2 || len(fact.Blocks) != 1 || fact.Blocks[0].Text != "мультиплексор терминала, конфиг в ~/.config/zellij" {
		t.Fatalf("fact not updated: %+v", fact)
	}
	thread, err := st.Get("zellij-setup", true)
	if err != nil {
		t.Fatalf("thread not created: %v", err)
	}
	if thread.Project != "nade-factory" || len(thread.Blocks) != 1 || thread.Blocks[0].Heading != "Где конфиг" {
		t.Fatalf("thread = %+v", thread)
	}
	items, err := st.ListItemsByName("films", "")
	if err != nil || len(items) != 1 || items[0].Title != "Дюна" || items[0].Note != "пересмотреть" {
		t.Fatalf("film list = %+v err=%v", items, err)
	}
}

func TestRunnerDryRunLeavesInboxUntouched(t *testing.T) {
	st := newGardenStore(t)
	if _, err := st.Dump("интересный факт про restic", "", "test"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// even a fenced answer is accepted
		replyJSON(t, w, "```json\n{\"actions\":[{\"type\":\"fact\",\"subject\":\"restic\",\"text\":\"restic делает бэкапы\"}]}\n```")
	}))
	defer srv.Close()

	runner := NewRunner(st, NewClient(srv.URL, "key", ""), quietLog())
	res, err := runner.RunOnce(context.Background(), Options{Limit: 5, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.Processed != 1 || res.Distilled != 0 || res.Applied != 0 || res.Failed != 0 {
		t.Fatalf("result = %+v", res)
	}
	if len(res.Outcomes) != 1 || len(res.Outcomes[0].Actions) != 1 || !strings.HasPrefix(res.Outcomes[0].Actions[0], "fact:") {
		t.Fatalf("outcomes = %+v", res.Outcomes)
	}
	pending, err := st.PendingCaptures(10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("dry run changed inbox: %+v err=%v", pending, err)
	}
	got, err := st.Recall(store.RecallQuery{Query: "restic", Type: "fact", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range got.Hits {
		if h.Type == "fact" {
			t.Fatalf("dry run wrote a fact: %+v", got.Hits)
		}
	}
	stats, err := st.GardenStats(7)
	if err != nil || stats.Runs != 0 || len(stats.Errors) != 0 {
		t.Fatalf("dry run polluted stats: %+v err=%v", stats, err)
	}
}

func TestRunnerBadAnswerCountsAttemptAndContinues(t *testing.T) {
	st := newGardenStore(t)
	if _, err := st.Dump("первый кривой", "", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Dump("второй нормальный", "", "test"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			replyJSON(t, w, "not json at all")
			return
		}
		replyJSON(t, w, `{"actions":[{"type":"none","reason":"шум"}]}`)
	}))
	defer srv.Close()

	runner := NewRunner(st, NewClient(srv.URL, "key", ""), quietLog())
	res, err := runner.RunOnce(context.Background(), Options{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res.Processed != 2 || res.Distilled != 1 || res.Failed != 1 {
		t.Fatalf("result = %+v", res)
	}
	pending, err := st.PendingCaptures(10)
	if err != nil || len(pending) != 1 || pending[0].Attempts != 1 {
		t.Fatalf("pending = %+v err=%v", pending, err)
	}
	stats, err := st.GardenStats(7)
	if err != nil || stats.Runs != 1 || stats.Failed != 1 || stats.Distilled != 1 || len(stats.Errors) != 1 {
		t.Fatalf("stats = %+v err=%v", stats, err)
	}
}

func TestRunnerProviderErrorStopsRun(t *testing.T) {
	st := newGardenStore(t)
	if _, err := st.Dump("что-то", "", "test"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"rate limited"}}`, http.StatusTooManyRequests)
	}))
	defer srv.Close()

	runner := NewRunner(st, NewClient(srv.URL, "key", ""), quietLog())
	_, err := runner.RunOnce(context.Background(), Options{Limit: 5})
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("want provider error, got %v", err)
	}
	pending, err := st.PendingCaptures(10)
	if err != nil || len(pending) != 1 || pending[0].Attempts != 0 {
		t.Fatalf("provider error should not burn an attempt: %+v err=%v", pending, err)
	}
	stats, err := st.GardenStats(7)
	if err != nil || stats.Runs != 0 || len(stats.Errors) != 1 || !strings.Contains(stats.Errors[0].Error, "429") {
		t.Fatalf("stats = %+v err=%v", stats, err)
	}
}

func TestRunnerLargeDumpAllowsMoreActions(t *testing.T) {
	st := newGardenStore(t)
	if _, err := st.Dump(strings.Repeat("длинная мысль про исследование. ", 120), "", "test"); err != nil {
		t.Fatal(err)
	}
	actions := []map[string]string{
		{"type": "fact", "subject": "мысль один", "text": "первый факт из длинного дампа"},
		{"type": "fact", "subject": "мысль два", "text": "второй факт из длинного дампа"},
		{"type": "fact", "subject": "мысль три", "text": "третий факт из длинного дампа"},
		{"type": "fact", "subject": "мысль четыре", "text": "четвёртый факт из длинного дампа"},
		{"type": "fact", "subject": "мысль пять", "text": "пятый факт из длинного дампа"},
		{"type": "fact", "subject": "мысль шесть", "text": "шестой факт из длинного дампа"},
	}
	raw, _ := json.Marshal(map[string]any{"actions": actions})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		replyJSON(t, w, string(raw))
	}))
	defer srv.Close()
	res, err := NewRunner(st, NewClient(srv.URL, "key", ""), quietLog()).
		RunOnce(context.Background(), Options{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res.Processed != 1 || res.Distilled != 1 || res.Applied != 6 || res.Failed != 0 {
		t.Fatalf("result = %+v", res)
	}
}

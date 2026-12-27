package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestFactLifecycle(t *testing.T) {
	st := newTestStore(t)
	res, err := st.RememberFact("zellij", "мультиплексор, layouts в ~/.config/zellij", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.Record.ID == "" || res.Record.Rev != 1 {
		t.Fatalf("unexpected record: %+v", res.Record)
	}

	got, err := st.Recall(RecallQuery{Query: "zellij", K: 8, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hits) == 0 || got.Hits[0].RecordID != res.Record.ID {
		t.Fatalf("recall did not find the fact: %+v", got.Hits)
	}
	if !strings.Contains(got.Text(), "zellij") {
		t.Fatalf("answer lacks the anchor: %q", got.Text())
	}

	// Stale rev is a conflict, not an overwrite.
	_, err = st.Revise(res.Record.ID, 99, json.RawMessage(`{"text":"x"}`), "test", "test")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	rec, err := st.Revise(res.Record.ID, 1, json.RawMessage(`{"text":"мультиплексор терминала"}`), "уточнил", "test")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Rev != 2 {
		t.Fatalf("rev after revise = %d, want 2", rec.Rev)
	}

	if _, err := st.Forget(res.Record.ID, "больше не нужно", "test"); err != nil {
		t.Fatal(err)
	}
	dead, _ := st.GetRecord(res.Record.ID)
	if dead.Status != "dead" {
		t.Fatalf("status = %s, want dead", dead.Status)
	}
	// A dead record disappears from recall unless asked for explicitly.
	after, err := st.Recall(RecallQuery{Query: "zellij", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range after.Hits {
		if h.RecordID == res.Record.ID {
			t.Fatal("dead record is still recalled")
		}
	}
	deadHits, err := st.Recall(RecallQuery{Query: "zellij", Status: "dead", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(deadHits.Hits) == 0 {
		t.Fatal("status=dead filter lost the record")
	}
}

func TestRecallStemsRussian(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.RememberFact("zellij", "мультиплексор терминала", "", 0, "test"); err != nil {
		t.Fatal(err)
	}
	got, err := st.Recall(RecallQuery{Query: "мультиплексоры", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hits) == 0 {
		t.Fatal("stemmed query found nothing")
	}
}

func TestProjectMemory(t *testing.T) {
	st := newTestStore(t)
	st.SetSecretPolicy("reject")
	rec, changed, err := st.ProjectSet("nade-factory", "secrets", "sops ops/secrets.enc.yaml", "test")
	if err != nil || !changed {
		t.Fatalf("set: %v changed=%v", err, changed)
	}
	if rec.ID == "" || rec.Type != "project" {
		t.Fatalf("bad project record: %+v", rec)
	}

	if _, _, err := st.ProjectSet("nade-factory", "deploy", "ghp_0123456789abcdefghijklmnopqrstuv", "test"); err == nil {
		t.Fatal("secret-looking value was accepted")
	}
	if _, _, err := st.ProjectSet("nade-factory", "frontend", "vite", "test"); err == nil {
		t.Fatal("unknown key was accepted")
	}

	got, err := st.Recall(RecallQuery{Query: "где ключ sops", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, h := range got.Hits {
		if strings.Contains(h.Text, "sops") {
			found = true
		}
	}
	if !found {
		t.Fatalf("project kv is not searchable: %q", got.Text())
	}

	kv, err := st.ProjectKV("nade-factory")
	if err != nil || len(kv) != 1 || kv[0].Key != "secrets" {
		t.Fatalf("kv: %+v %v", kv, err)
	}
}

func TestProjectFilterReportsOutside(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.RememberFact("zellij", "мультиплексор", "nade-factory", 0, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RememberFact("zellij-layouts", "layouts для zellij", "personal-site", 0, "test"); err != nil {
		t.Fatal(err)
	}
	got, err := st.Recall(RecallQuery{Query: "zellij", Project: "nade-factory", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range got.Hits {
		if h.Project != "nade-factory" {
			t.Fatalf("hard filter leaked %q", h.Project)
		}
	}
	// The bug this test missed in v3: the project column was dropped from
	// loadHits, so every hit had Project == "" and the filter returned nothing.
	if len(got.Hits) == 0 || got.Hits[0].Project != "nade-factory" {
		t.Fatalf("own record not found through the filter: %+v", got)
	}
	if got.Outside == 0 {
		t.Fatalf("outside count missing: %+v", got)
	}
	if !strings.Contains(got.Text(), "more:") {
		t.Fatalf("answer does not report what was cut: %q", got.Text())
	}

	// A filter that cuts everything must still say so, otherwise the agent
	// concludes the fact does not exist at all.
	if _, err := st.RememberFact("archivo-black", "нет кириллицы", "personal-site", 0, "test"); err != nil {
		t.Fatal(err)
	}
	none, err := st.Recall(RecallQuery{Query: "archivo", Project: "nade-factory", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(none.Hits) != 0 {
		t.Fatalf("filter leaked: %+v", none.Hits)
	}
	if none.Outside == 0 || !strings.Contains(none.Text(), "more:") {
		t.Fatalf("zero-inside answer hides the outside hit: %+v %q", none, none.Text())
	}
}

func TestSecretsDefaultAllow(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.Dump("ghp_0123456789abcdefghijklmnopqrstuv", "", "test"); err != nil {
		t.Fatalf("default policy must allow: %v", err)
	}
	st.SetSecretPolicy("reject")
	if _, err := st.Dump("ghp_0123456789abcdefghijklmnopqrstuv", "", "test"); err == nil {
		t.Fatal("reject policy did not block")
	}
}

func TestDumpRejectsSecrets(t *testing.T) {
	st := newTestStore(t)
	st.SetSecretPolicy("reject")
	if _, err := st.Dump("github token ghp_0123456789abcdefghijklmnopqrstuv", "", "test"); err == nil {
		t.Fatal("secret accepted")
	}
	if _, err := st.Dump("мысли про zellij", "", "test"); err != nil {
		t.Fatal(err)
	}
}

func TestReviseUnknownField(t *testing.T) {
	st := newTestStore(t)
	res, err := st.RememberFact("zellij", "мультиплексор", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Revise(res.Record.ID, 1, json.RawMessage(`{"txet":"опечатка"}`), "test", "test")
	var inv *Invalid
	if !errors.As(err, &inv) {
		t.Fatalf("typo in patch must be rejected, got %v", err)
	}
}

func TestBackup(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.RememberFact("zellij", "мультиплексор", "", 0, "test"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path, err := st.Backup(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	if path == "" {
		t.Fatal("no backup path")
	}
	open, err := Open(path)
	if err != nil {
		t.Fatalf("backup is not a usable database: %v", err)
	}
	defer open.Close()
	r, err := open.Recall(RecallQuery{Query: "zellij", K: 5, Budget: 1200})
	if err != nil || len(r.Hits) == 0 {
		t.Fatalf("restore drill failed: %v %+v", err, r)
	}
}

func TestParseSince(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	got, err := ParseSince("7d", now)
	if err != nil || got != now.Unix()-7*86400 {
		t.Fatalf("7d: %d %v", got, err)
	}
	if _, err := ParseSince("вчера", now); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestSubjectChannelInSentence(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.RememberFact("zellij", "мультиплексор терминала", "", 0, "test"); err != nil {
		t.Fatal(err)
	}
	// The old subject channel compared the whole normalized query, so a
	// sentence around the anchor never reached subject at all.
	got, err := st.Recall(RecallQuery{Query: "что там с zellij", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hits) == 0 {
		t.Fatal("no hits for subject inside a sentence")
	}
	if !strings.Contains(got.Hits[0].Channel, "subject") {
		t.Fatalf("channel = %q, want subject", got.Hits[0].Channel)
	}
	if got.Hits[0].Project != "" {
		t.Fatalf("personal project rendered as %q", got.Hits[0].Project)
	}
}

func TestProjectSubjectIsNormalized(t *testing.T) {
	st := newTestStore(t)
	if _, _, err := st.ProjectSet("nade-factory", "run", "docker compose up", "test"); err != nil {
		t.Fatal(err)
	}
	rec, err := st.GetRecord("nade-factory")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Subject != "nade factory" {
		t.Fatalf("project subject = %q, want normalized", rec.Subject)
	}
	// The old form stored the slug, so this sentence found only lex.
	res, err := st.Recall(RecallQuery{Query: "как деплоить nade-factory", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 || !strings.Contains(res.Hits[0].Channel, "subject") {
		t.Fatalf("project not found through subject: %+v", res.Hits)
	}
}

func TestSubjectWithStopword(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.RememberFact("ключ от sops", "ops/secrets.enc.yaml", "", 0, "test"); err != nil {
		t.Fatal(err)
	}
	res, err := st.Recall(RecallQuery{Query: "где ключ от sops", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 || !strings.Contains(res.Hits[0].Channel, "subject") {
		t.Fatalf("stopword subject missed: %+v", res.Hits)
	}
}

func TestMigrateV4NormalizesProjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ProjectSet("nade-factory", "run", "docker compose up", "test"); err != nil {
		t.Fatal(err)
	}
	// Simulate a v3 database: slug as subject, old version number.
	if _, err := st.db.Exec(`UPDATE record SET subject = 'nade-factory' WHERE type = 'project'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`PRAGMA user_version = 3`); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	rec, err := st2.GetRecord("nade-factory")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Subject != "nade factory" {
		t.Fatalf("migration left subject %q", rec.Subject)
	}
}

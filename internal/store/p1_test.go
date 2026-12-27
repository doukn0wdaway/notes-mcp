package store

import (
	"strings"
	"testing"
)

func TestThreadAppend(t *testing.T) {
	st := newTestStore(t)
	first, err := st.ThreadAppend("brand identity", "Типографика", "Archivo Black не подходит для кириллицы", "nade-factory", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if first.Record.Type != "thread" || first.Block.Ord != 1 {
		t.Fatalf("bad first block: %+v", first)
	}
	second, err := st.ThreadAppend("brand identity", "Какой шрифт?", "Нужен гротеск с кириллицей", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if second.Block.Kind != "open" {
		t.Fatalf("question block kind = %q, want open", second.Block.Kind)
	}
	if second.Record.Rev != 3 {
		t.Fatalf("rev = %d, want 3", second.Record.Rev)
	}
	if second.Record.Project != "nade-factory" {
		t.Fatalf("project not inherited: %q", second.Record.Project)
	}

	preview, err := st.Get("brand-identity", false)
	if err != nil {
		t.Fatal(err)
	}
	full, err := st.Get("brand-identity", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Blocks) > len(full.Blocks) || len(full.Blocks) != 2 {
		t.Fatalf("expand: preview=%d full=%d", len(preview.Blocks), len(full.Blocks))
	}
	got, err := st.Recall(RecallQuery{Query: "кириллица", K: 5, Budget: 1200})
	if err != nil || len(got.Hits) == 0 {
		t.Fatalf("thread block not searchable: %v %+v", err, got)
	}
}

func TestListLifecycle(t *testing.T) {
	st := newTestStore(t)
	item, created, err := st.ListAdd("films", "Дюна", "want", 8, "пересмотреть", "", nil, "test")
	if err != nil || !created {
		t.Fatalf("add: %v created=%v", err, created)
	}
	dup, created, err := st.ListAdd("films", "  дюна ", "", 0, "", "", nil, "test")
	if err != nil || created || dup.ID != item.ID {
		t.Fatalf("dedup failed: %+v created=%v err=%v", dup, created, err)
	}

	done := "done"
	updated, err := st.ListSet(item.ID, nil, &done, nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if updated.DoneAt == 0 {
		t.Fatal("done_at not stamped")
	}
	want := "want"
	back, err := st.ListSet(item.ID, nil, &want, nil, nil, "test")
	if err != nil || back.DoneAt != 0 {
		t.Fatalf("done_at not cleared: %+v %v", back, err)
	}

	rec, err := st.Get("films", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Items) != 1 || rec.Items[0].Title != "Дюна" {
		t.Fatalf("list get: %+v", rec.Items)
	}
}

func TestPeopleContract(t *testing.T) {
	st := newTestStore(t)
	_, _, err := st.ListAdd("people", "Аня", "want", 0, "", "", nil, "test")
	if err == nil {
		t.Fatal("people item without telegram_id accepted")
	}
	item, _, err := st.ListAdd("people", "Аня", "want", 0, "", "", map[string]any{"telegram_id": 42, "aliases": []any{"anya"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if item.ID == "" {
		t.Fatal("no item id")
	}
	if _, _, err := st.ListAdd("people", "Аня дубль", "want", 0, "", "", map[string]any{"telegram_id": 42}, "test"); err == nil {
		t.Fatal("duplicate telegram_id accepted")
	}
	if _, _, err := st.ListAdd("people", "Без алиасов", "want", 0, "", "", map[string]any{"telegram_id": 43, "aliases": "anya"}, "test"); err == nil {
		t.Fatal("aliases not validated")
	}
}

func TestLinks(t *testing.T) {
	st := newTestStore(t)
	a, _ := st.RememberFact("zellij", "мультиплексор", "", 0, "test")
	b, _ := st.RememberFact("tmux", "другой мультиплексор", "", 0, "test")
	if _, err := st.Link(a.Record.ID, b.Record.ID, "see-also", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Link(a.Record.ID, a.Record.ID, "see-also", "test"); err == nil {
		t.Fatal("self link accepted")
	}
	if _, err := st.Link(a.Record.ID, b.Record.ID, "nah", "test"); err == nil {
		t.Fatal("unknown kind accepted")
	}
	view, err := st.Get(a.Record.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Links) != 1 || view.Links[0].Dst != b.Record.ID {
		t.Fatalf("links in get: %+v", view.Links)
	}
}

func TestReview(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.Dump("сырая мысль про zellij", "", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RememberFact("zellij", "первый", "", 0, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RememberFact("zellij", "второй", "", 0, "test"); err != nil {
		t.Fatal(err)
	}
	out, err := st.Review(10)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"INBOX 1", "DUPES 1", "zellij"} {
		if !strings.Contains(out, want) {
			t.Fatalf("review lacks %q:\n%s", want, out)
		}
	}
}

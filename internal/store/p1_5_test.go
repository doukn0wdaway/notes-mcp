package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBlockEditDelete(t *testing.T) {
	st := newTestStore(t)
	res, err := st.ThreadAppend("server memory", "Где живёт", "старыймаркер на naboo в /root/notes", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.ThreadAppend("server memory", "Бэкап", "vacuum into раз в час", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	edited, err := st.BlockEdit(res.Record.ID, 1, "на naboo, /root/notes/data", "test")
	if err != nil {
		t.Fatal(err)
	}
	if edited.Text == "" {
		t.Fatal("no edited block")
	}
	got, err := st.Recall(RecallQuery{Query: "/root/notes/data", K: 5, Budget: 1200})
	if err != nil || len(got.Hits) == 0 {
		t.Fatalf("edited text not searchable: %v %+v", err, got)
	}
	old, err := st.Recall(RecallQuery{Query: "старыймаркер", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range old.Hits {
		if h.BlockID == edited.ID {
			t.Fatalf("old block text still indexed: %+v", h)
		}
	}

	if err := st.BlockDelete(res.Record.ID, 1, "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.BlockDelete(second.Record.ID, 2, "test"); err == nil {
		t.Fatal("last block deleted")
	}
}

func TestThreadRevise(t *testing.T) {
	st := newTestStore(t)
	res, err := st.ThreadAppend("brand identity", "Типографика", "Archivo Black не подходит для кириллицы", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	patch := json.RawMessage(`{"title":"Шрифты бренда","subject":"university","occurred_at":1700000000,"status":"done"}`)
	rec, err := st.Revise(res.Record.ID, res.Record.Rev, patch, "переименовал", "test")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Title != "Шрифты бренда" || rec.Subject != "university" || rec.OccurredAt != 1700000000 || rec.Status != "done" {
		t.Fatalf("revise thread: %+v", rec)
	}
	if rec.Slug != "brand-identity" {
		t.Fatalf("slug changed: %s", rec.Slug)
	}
	got, err := st.Recall(RecallQuery{Query: "university", K: 5, Budget: 1200})
	if err != nil || len(got.Hits) == 0 {
		t.Fatalf("subject facet not searchable: %v %+v", err, got)
	}
	view, err := st.Get("brand-identity", true)
	if err != nil {
		t.Fatal(err)
	}
	if view.Title != "Шрифты бренда" {
		t.Fatalf("title not updated: %+v", view.Record)
	}
}

func TestBrowse(t *testing.T) {
	st := newTestStore(t)
	old, err := st.RememberFact("архив", "старое", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Revise(old.Record.ID, 1, json.RawMessage(`{"occurred_at":1600000000}`), "дата", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ThreadAppend("заметка", "Раздел", "тело", "nade-factory", "university", "test"); err != nil {
		t.Fatal(err)
	}
	out, err := st.BrowseText(BrowseQuery{Type: "thread"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "заметка") || strings.Contains(out, "архив") {
		t.Fatalf("type filter: %s", out)
	}
	out, err = st.BrowseText(BrowseQuery{Subject: "university"})
	if err != nil || !strings.Contains(out, "заметка") {
		t.Fatalf("subject filter: %v %s", err, out)
	}
	out, err = st.BrowseText(BrowseQuery{Until: 1650000000})
	if err != nil || !strings.Contains(out, "архив") || strings.Contains(out, "заметка") {
		t.Fatalf("until filter: %v %s", err, out)
	}
	page, total, err := st.Browse(BrowseQuery{Limit: 1})
	if err != nil || len(page) != 1 || total != 2 {
		t.Fatalf("pagination: %v %d %d", err, len(page), total)
	}
}

func TestCaptureInRecall(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.Dump("кварц в подвале, разобрать позже", "", "test"); err != nil {
		t.Fatal(err)
	}
	got, err := st.Recall(RecallQuery{Query: "кварц", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hits) == 0 || got.Hits[0].Type != "capture" || got.Hits[0].Channel != "inbox" {
		t.Fatalf("capture not recalled: %+v", got.Hits)
	}
	if !strings.Contains(got.Text(), "inbox") {
		t.Fatalf("inbox marker missing: %q", got.Text())
	}
}

func TestListItemsRenameUnlink(t *testing.T) {
	st := newTestStore(t)
	item, _, err := st.ListAdd("films", "Дюна", "want", 7, "", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	title := "Дюна (2021)"
	if _, err := st.ListSet(item.ID, &title, nil, nil, nil, "test"); err != nil {
		t.Fatal(err)
	}
	items, err := st.ListItemsByName("films", "")
	if err != nil || len(items) != 1 || items[0].Title != "Дюна (2021)" {
		t.Fatalf("list_items: %+v %v", items, err)
	}
	dropped := "dropped"
	if _, err := st.ListSet(item.ID, nil, &dropped, nil, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if items, _ := st.ListItemsByName("films", ""); len(items) != 0 {
		t.Fatalf("dropped item shown: %+v", items)
	}

	a, _ := st.RememberFact("zellij", "мультиплексор", "", 0, "test")
	b, _ := st.RememberFact("tmux", "другой", "", 0, "test")
	if _, err := st.Link(a.Record.ID, b.Record.ID, "see-also", "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.Unlink(a.Record.ID, b.Record.ID, "", "test"); err != nil {
		t.Fatal(err)
	}
	view, _ := st.Get(a.Record.ID, false)
	if len(view.Links) != 0 {
		t.Fatalf("link survived unlink: %+v", view.Links)
	}
}

func TestUntilFilter(t *testing.T) {
	st := newTestStore(t)
	res, err := st.RememberFact("архив", "старое событие", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Revise(res.Record.ID, 1, json.RawMessage(`{"occurred_at":1600000000}`), "дата", "test"); err != nil {
		t.Fatal(err)
	}
	before, err := st.Recall(RecallQuery{Query: "архив", Until: 1500000000, K: 5, Budget: 1200})
	if err != nil || len(before.Hits) != 0 {
		t.Fatalf("until did not cut: %v %+v", err, before.Hits)
	}
	after, err := st.Recall(RecallQuery{Query: "архив", Until: 1700000000, K: 5, Budget: 1200})
	if err != nil || len(after.Hits) == 0 {
		t.Fatalf("until cut too much: %v %+v", err, after.Hits)
	}
}

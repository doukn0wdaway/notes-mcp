package store

import (
	"encoding/json"
	"strings"
	"testing"
)

// Lists have no blocks, so without item_fts a film or a contact is invisible
// to recall.
func TestListItemIsSearchable(t *testing.T) {
	st := newTestStore(t)
	item, _, err := st.ListAdd("films", "Магическая битва", "active", 0, "аниме, 1 сезон", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}

	res, err := st.Recall(RecallQuery{Query: "Магическая битва", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 {
		t.Fatalf("item is not searchable: %+v", res)
	}
	top := res.Hits[0]
	if top.BlockID != item.ID || top.Type != "list" || top.Channel != "item" {
		t.Fatalf("unexpected top hit: %+v", top)
	}
	if top.RecordID != item.ListID {
		t.Fatalf("hit must point at the list, got %s", top.RecordID)
	}

	// Renaming the item rewrites its FTS row instead of leaving the old text.
	newTitle := "Магическая битва 2"
	if _, err := st.ListSet(item.ID, &newTitle, nil, nil, nil, "test"); err != nil {
		t.Fatal(err)
	}
	old, err := st.Recall(RecallQuery{Query: "Магическая битва", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range old.Hits {
		if h.BlockID == item.ID && !strings.Contains(strings.ToLower(h.Text), "2") {
			t.Fatalf("stale title is still indexed: %+v", h)
		}
	}
	if res, err := st.Recall(RecallQuery{Query: "Магическая битва 2", K: 5, Budget: 1200}); err != nil || len(res.Hits) == 0 {
		t.Fatalf("renamed item not searchable: %v %+v", err, res)
	}
}

// Project memory lives once, as blocks kind=kv: no kv row to drift from the
// search copy.
func TestProjectKVHasOneCopy(t *testing.T) {
	st := newTestStore(t)
	if _, _, err := st.ProjectSet("nex 2.0", "run", "первая версия", "test"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ProjectSet("nex 2.0", "run", "вторая версия", "test"); err != nil {
		t.Fatal(err)
	}

	var n int
	if err := st.db.QueryRow(`SELECT count(*) FROM block WHERE kind = 'kv'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("want one kv block, got %d", n)
	}

	kv, err := st.ProjectKV("nex 2.0")
	if err != nil {
		t.Fatal(err)
	}
	if len(kv) != 1 || kv[0].Key != "run" || kv[0].Value != "вторая версия" {
		t.Fatalf("kv read: %+v", kv)
	}

	view, err := st.Get("nex-2-0", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.KV) != 1 || view.KV[0].Value != "вторая версия" {
		t.Fatalf("get kv: %+v", view.KV)
	}
}

// The discriminator and block.kind are guarded in the schema, not only in the
// tool handlers: a direct INSERT cannot invent a type.
func TestTypeAndKindGuards(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.db.Exec(`INSERT INTO record(id, type, slug, title, created_at, updated_at)
		VALUES('r.bad', 'research', 'bad', 'bad', 0, 0)`); err == nil {
		t.Fatal("record with an unknown type was accepted")
	} else if !strings.Contains(err.Error(), "record.type") {
		t.Fatalf("unexpected error: %v", err)
	}

	rec, err := st.RememberFact("гард", "проверка", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO block(id, record_id, ord, text, kind, search)
		VALUES('b.bad', ?, 9, 'x', 'weird', '')`, rec.Record.ID); err == nil {
		t.Fatal("block with an unknown kind was accepted")
	} else if !strings.Contains(err.Error(), "block.kind") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// revise on a fact used to compute the new body and then write the old one:
// the revision was recorded, the text was not.
func TestFactReviseTextApplies(t *testing.T) {
	st := newTestStore(t)
	res, err := st.RememberFact("старое", "первый текст", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Revise(res.Record.ID, 1, json.RawMessage(`{"text":"второй текст"}`), "правка", "test"); err != nil {
		t.Fatal(err)
	}
	view, err := st.Get(res.Record.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Blocks) != 1 || view.Blocks[0].Text != "второй текст" {
		t.Fatalf("text not revised: %+v", view.Blocks)
	}
}

func TestListItemProjectFilter(t *testing.T) {
	st := newTestStore(t)
	if _, _, err := st.ListAdd("films", "Дюна", "done", 0, "", "personal-site", nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ListAdd("sequels", "Дюна 2", "want", 0, "", "nade-factory", nil, "test"); err != nil {
		t.Fatal(err)
	}
	res, err := st.Recall(RecallQuery{Query: "Дюна", Project: "nade-factory", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 || res.Hits[0].Project != "nade-factory" {
		t.Fatalf("in-project item lost: %+v", res.Hits)
	}
	if res.Outside == 0 {
		t.Fatalf("outside item not counted: %+v", res)
	}
}

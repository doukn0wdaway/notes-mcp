package store

import (
	"strings"
	"testing"
)

// record.slug is unique across types, while lookups are scoped by type. A name
// taken in another type's namespace (list "nex-2.0" next to project nex-2-0)
// used to get a numbered slug and vanish from its own lookup: list_add then
// created a fresh list on every call.
func TestListSurvivesSlugOwnedByAnotherType(t *testing.T) {
	st := newTestStore(t)
	if _, _, err := st.ProjectSet("nex 2.0", "run", "тестовый проект", "test"); err != nil {
		t.Fatal(err)
	}

	first, created, err := st.ListAdd("nex-2.0", "Трекер финансов", "want", 0, "", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("first list_add must create the list")
	}
	second, created, err := st.ListAdd("nex-2.0", "Воркер напоминаний", "want", 0, "", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("second item must be created")
	}
	if second.ListID != first.ListID {
		t.Fatalf("list_add forked the list: %s then %s", first.ListID, second.ListID)
	}

	var lists int
	if err := st.db.QueryRow(`SELECT count(*) FROM record WHERE type = 'list'`).Scan(&lists); err != nil {
		t.Fatal(err)
	}
	if lists != 1 {
		t.Fatalf("want one list record, got %d", lists)
	}

	items, err := st.ListItemsByName("nex-2.0", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("list_items must find both items, got %d", len(items))
	}
}

// The same for threads: a thread named like an existing list must keep
// appending to one record instead of spawning "задачи-2", "задачи-3", ...
func TestThreadDoesNotForkNextToSameNamedList(t *testing.T) {
	st := newTestStore(t)
	if _, _, err := st.ListAdd("задачи", "Трекер финансов", "want", 0, "", "", nil, "test"); err != nil {
		t.Fatal(err)
	}

	first, err := st.ThreadAppend("задачи", "Очередь работ", "первый блок", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.ThreadAppend("задачи", "Ещё", "второй блок", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if second.Record.ID != first.Record.ID {
		t.Fatalf("thread forked: %s then %s", first.Record.ID, second.Record.ID)
	}
	if second.Block.Ord != first.Block.Ord+1 {
		t.Fatalf("blocks not appended: ord %d after %d", second.Block.Ord, first.Block.Ord)
	}

	var threads int
	if err := st.db.QueryRow(`SELECT count(*) FROM record WHERE type = 'thread'`).Scan(&threads); err != nil {
		t.Fatal(err)
	}
	if threads != 1 {
		t.Fatalf("want one thread record, got %d", threads)
	}
}

// Slugs written before the type prefix existed keep working: "задачи-2" is
// what the old allocation produced, and it must still be found by name.
func TestThreadFindsLegacyNumberedSlug(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.db.Exec(`INSERT INTO record(id, type, subject, slug, title, status, rank, rev, created_at, updated_at)
		VALUES('r.old', 'thread', 'задачи', 'задачи-2', 'задачи-2', 'live', 0, 1, 0, 0)`); err != nil {
		t.Fatal(err)
	}

	res, err := st.ThreadAppend("задачи", "Очередь работ", "новый блок", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.Record.ID != "r.old" {
		t.Fatalf("expected to append to r.old, got %s", res.Record.ID)
	}
	if res.Record.Slug != "задачи-2" {
		t.Fatalf("slug must stay put, got %s", res.Record.Slug)
	}
}

// A forgotten list must not absorb new items: the new list gets its own slug
// and the fresh lookups still land on it.
func TestForgottenListDoesNotResurrect(t *testing.T) {
	st := newTestStore(t)
	old, _, err := st.ListAdd("хотелки", "велосипед", "want", 0, "", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Forget(old.ListID, "список больше не нужен", "test"); err != nil {
		t.Fatal(err)
	}

	fresh, created, err := st.ListAdd("хотелки", "палатка", "want", 0, "", "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("new item must be created")
	}
	if fresh.ListID == old.ListID {
		t.Fatal("a dead list was resurrected")
	}
	items, err := st.ListItemsByName("хотелки", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ListID != fresh.ListID {
		t.Fatalf("list_items must read the live list, got %+v", items)
	}
}

// The legacy fallback matches "name-<number>", not any name that merely
// starts the same way: "a-b-2" must not answer for "a".
func TestNumberedFallbackIsExact(t *testing.T) {
	st := newTestStore(t)
	other, err := st.ThreadAppend("a-b-2", "Чужой тред", "блок", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}

	res, err := st.ThreadAppend("a", "Свой тред", "блок", "", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.Record.ID == other.Record.ID {
		t.Fatalf("thread %q matched %q", "a", other.Record.Slug)
	}
}

// A list belongs to at most one project, fixed on its first add.
func TestListBelongsToProject(t *testing.T) {
	st := newTestStore(t)
	if _, _, err := st.ListAdd("задачи", "Трекер финансов", "want", 0, "", "nex-2-0", nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ListAdd("хотелки", "Палатка", "want", 0, "", "", nil, "test"); err != nil {
		t.Fatal(err)
	}

	rows, total, err := st.Browse(BrowseQuery{Type: "list", Project: "nex-2-0"})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(rows) != 1 || rows[0].Title != "задачи" {
		t.Fatalf("browse by project must return the list, got %d/%+v", total, rows)
	}

	// The project is set once: a later add without it must not move the list.
	if _, _, err := st.ListAdd("задачи", "Воркер напоминаний", "want", 0, "", "", nil, "test"); err != nil {
		t.Fatal(err)
	}
	rec, err := st.ListByName("задачи")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Project != "nex-2-0" {
		t.Fatalf("list lost its project: %q", rec.Project)
	}

	// A personal list stays out of every project.
	rows, total, err = st.Browse(BrowseQuery{Type: "list", Project: "nex-2-0"})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || rows[0].Title != "задачи" {
		t.Fatalf("personal list leaked into the project: %d/%+v", total, rows)
	}
}

// Projects had the same hole: project_set upserts by slug, so a fact or a
// thread owning that slug produced a new project record on every call.
func TestProjectSetDoesNotForkNextToFact(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.RememberFact("nex", "заметка про имя", "", 0, "test"); err != nil {
		t.Fatal(err)
	}

	first, _, err := st.ProjectSet("nex", "run", "первая строка", "test")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := st.ProjectSet("nex", "deploy", "вторая строка", "test")
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID {
		t.Fatalf("project_set forked: %s then %s", first.ID, second.ID)
	}
	if !strings.HasPrefix(second.Slug, "project-") {
		t.Fatalf("want a type-prefixed slug, got %q", second.Slug)
	}

	var projects int
	if err := st.db.QueryRow(`SELECT count(*) FROM record WHERE type = 'project'`).Scan(&projects); err != nil {
		t.Fatal(err)
	}
	if projects != 1 {
		t.Fatalf("want one project record, got %d", projects)
	}
}

package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// A v1 database must migrate in place: research becomes thread, occurred_at
// appears, and existing captures become searchable.
func TestMigrationV1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE record(
			id text primary key, type text not null, subject text, slug text unique,
			title text not null, project text, status text not null default 'live',
			rank integer not null default 0, rev integer not null default 1,
			created_at integer not null, updated_at integer not null,
			accessed_at integer, accessed_count integer not null default 0);
		CREATE TABLE block(
			id text primary key, record_id text, ord integer, heading text, text text,
			kind text, project text, search text not null default '');
		CREATE VIRTUAL TABLE block_fts USING fts5(search, tokenize='unicode61 remove_diacritics 2');
		CREATE VIRTUAL TABLE anchor_fts USING fts5(anchor, tokenize='trigram');
		CREATE TABLE capture(
			id integer primary key, at integer, text text not null, project text,
			client_id text, distilled_at integer, attempts integer default 0);
		CREATE TABLE kv(
			record_id text, key text not null, value text not null,
			ord integer not null default 0, primary key(record_id, key, ord));
		CREATE TABLE list_item(
			id text primary key, list_id text not null, title text not null, norm text not null,
			state text not null, added_at integer not null, done_at integer, rating integer,
			note text, attrs text);
		INSERT INTO record(id, type, slug, title, created_at, updated_at)
			VALUES('r.1', 'research', 'old', 'old thread', 1, 1);
		INSERT INTO capture(id, at, text) VALUES(1, 2, 'старая мысль');
		PRAGMA user_version = 1;
	`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("migration: %v", err)
	}
	defer st.Close()
	rec, err := st.GetRecord("r.1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Type != "thread" {
		t.Fatalf("type = %q, want thread", rec.Type)
	}
	got, err := st.Recall(RecallQuery{Query: "старая мысль", K: 5, Budget: 1200})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if len(got.Hits) == 0 || got.Hits[0].Type != "capture" {
		t.Fatalf("capture_fts not backfilled: %+v", got.Hits)
	}
}

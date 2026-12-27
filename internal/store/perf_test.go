package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"notes/internal/text"
)

// seed50k fills the database with 50k blocks without going through the write
// API: the point is the read path, not insert speed.
func seed50k(b *testing.B, st *Store) {
	b.Helper()
	tx, err := st.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	now := st.nowInt()
	const n = 50000
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("f.%x", i)
		subject := fmt.Sprintf("subject %d", i%500)
		body := fmt.Sprintf("заметка %d мультиплексор панель терминал конфигурация %d", i, i)
		project := fmt.Sprintf("proj%d", i%20)
		res, err := tx.Exec(`INSERT INTO record(id, type, subject, slug, title, project, status, rank, rev, created_at, updated_at)
			VALUES(?, 'fact', ?, ?, ?, ?, 'live', 0, 1, ?, ?)`, id, subject, id, subject, project, now, now)
		if err != nil {
			b.Fatal(err)
		}
		rowid, _ := res.LastInsertId()
		search := text.SearchText(subject, body)
		br, err := tx.Exec(`INSERT INTO block(id, record_id, ord, heading, text, kind, search)
			VALUES(?, ?, 0, ?, ?, 'body', ?)`, id+".0", id, subject, body, search)
		if err != nil {
			b.Fatal(err)
		}
		browid, _ := br.LastInsertId()
		if _, err := tx.Exec(`INSERT INTO block_fts(rowid, search) VALUES(?,?)`, browid, search); err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO anchor_fts(rowid, anchor) VALUES(?,?)`, rowid, text.Normalize(subject)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkOutside50k isolates the summary that runs when the project filter
// cut everything: no LIMIT, one UNION over the same FTS rows.
func BenchmarkOutside50k(b *testing.B) {
	st, err := Open(filepath.Join(b.TempDir(), "notes.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	seed50k(b, st)
	q := RecallQuery{Query: "мультиплексор", Project: "proj-empty"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := st.outsideSummary(q)
		if err != nil {
			b.Fatal(err)
		}
		if out.n == 0 {
			b.Fatal("no outside hits")
		}
	}
}

func BenchmarkRecall50k(b *testing.B) {
	st, err := Open(filepath.Join(b.TempDir(), "notes.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	seed50k(b, st)

	cases := []struct {
		name    string
		query   string
		project string
	}{
		{"subject", "subject 42", ""},
		{"lexical", "мультиплексор", ""},
		{"multiword", "мультиплексор панель терминал", ""},
		// outsideSummary only runs with a project filter and has no LIMIT:
		// the common word is in all 50k blocks, the rare one in few.
		{"filtered_common", "мультиплексор", "proj7"},
		{"filtered_rare", "subject 42", "proj7"},
		{"filtered_empty", "мультиплексор", "proj-empty"},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := st.Recall(RecallQuery{Query: c.query, Project: c.project, K: 8, Budget: 1200})
				if err != nil {
					b.Fatal(err)
				}
				if len(res.Hits) == 0 && c.project != "proj-empty" {
					b.Fatal("no hits")
				}
			}
		})
	}
}

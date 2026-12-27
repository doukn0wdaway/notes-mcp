package store

import (
	"database/sql"
	"fmt"
	"strings"
)

type Link struct {
	Src  string `json:"src"`
	Dst  string `json:"dst"`
	Kind string `json:"kind"`
}

var linkKinds = map[string]bool{
	"see-also": true, "supersedes": true, "contradicts": true, "part-of": true, "depends-on": true,
}

// Link connects two records. Supersedes is deliberately just an edge: recall
// still shows the old record, and the agent decides whether it still applies.
func (s *Store) Link(src, dst, kind, clientID string) (Link, error) {
	src, dst, kind = strings.TrimSpace(src), strings.TrimSpace(dst), strings.TrimSpace(kind)
	if src == "" || dst == "" {
		return Link{}, invalid("src and dst are required")
	}
	if !linkKinds[kind] {
		return Link{}, invalid("kind must be see-also, supersedes, contradicts, part-of or depends-on")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Link{}, err
	}
	defer tx.Rollback()

	srcRec, err := s.recordTx(tx, src)
	if err == sql.ErrNoRows {
		return Link{}, invalid("src not found: %s", src)
	}
	if err != nil {
		return Link{}, err
	}
	dstRec, err := s.recordTx(tx, dst)
	if err == sql.ErrNoRows {
		return Link{}, invalid("dst not found: %s", dst)
	}
	if err != nil {
		return Link{}, err
	}
	if srcRec.ID == dstRec.ID {
		return Link{}, invalid("a record cannot link to itself")
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO link(src, dst, kind, created_at) VALUES(?,?,?,?)`,
		srcRec.ID, dstRec.ID, kind, s.nowInt()); err != nil {
		return Link{}, err
	}
	if err := s.event(tx, "link.create", clientID, map[string]any{"src": srcRec.ID, "dst": dstRec.ID, "kind": kind}); err != nil {
		return Link{}, err
	}
	if err := tx.Commit(); err != nil {
		return Link{}, err
	}
	return Link{Src: srcRec.ID, Dst: dstRec.ID, Kind: kind}, nil
}

// Unlink removes an edge. An empty kind removes every edge between the pair.
func (s *Store) Unlink(src, dst, kind, clientID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	srcRec, err := s.recordTx(tx, src)
	if err == ErrNotFound {
		return invalid("src not found: %s", src)
	}
	if err != nil {
		return err
	}
	dstRec, err := s.recordTx(tx, dst)
	if err == ErrNotFound {
		return invalid("dst not found: %s", dst)
	}
	if err != nil {
		return err
	}
	var res sql.Result
	if kind == "" {
		res, err = tx.Exec(`DELETE FROM link WHERE src = ? AND dst = ?`, srcRec.ID, dstRec.ID)
	} else {
		res, err = tx.Exec(`DELETE FROM link WHERE src = ? AND dst = ? AND kind = ?`, srcRec.ID, dstRec.ID, kind)
	}
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if err := s.event(tx, "link.delete", clientID, map[string]any{"src": srcRec.ID, "dst": dstRec.ID, "kind": kind}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Links(recordID string) ([]Link, error) {
	rows, err := s.db.Query(`SELECT src, dst, kind FROM link WHERE src = ? OR dst = ? ORDER BY kind`, recordID, recordID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.Src, &l.Dst, &l.Kind); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Review is the "what needs a human/model decision" queue: undistilled
// captures, duplicate facts by subject, and open questions older than a month.
func (s *Store) Review(limit int) (string, error) {
	if limit < 1 || limit > 100 {
		limit = 20
	}
	var b strings.Builder

	var captures, dupeGroups, oldOpen int
	_ = s.db.QueryRow(`SELECT count(*) FROM capture WHERE distilled_at IS NULL`).Scan(&captures)
	_ = s.db.QueryRow(`SELECT count(*) FROM (SELECT subject FROM record WHERE type = 'fact' AND status != 'dead'
		GROUP BY subject HAVING count(*) > 1)`).Scan(&dupeGroups)
	_ = s.db.QueryRow(`SELECT count(*) FROM block b JOIN record r ON r.id = b.record_id
		WHERE b.kind = 'open' AND r.status != 'dead' AND r.updated_at < ?`, s.nowInt()-30*86400).Scan(&oldOpen)
	fmt.Fprintf(&b, "INBOX %d · DUPES %d · OLD OPEN %d\n", captures, dupeGroups, oldOpen)

	b.WriteString("\nINBOX (undistilled dumps)\n")
	rows, err := s.db.Query(`SELECT id, at, text FROM capture WHERE distilled_at IS NULL ORDER BY at LIMIT ?`, limit)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id, at int64
		var body string
		if err := rows.Scan(&id, &at, &body); err != nil {
			rows.Close()
			return "", err
		}
		fmt.Fprintf(&b, "  #%d  %s\n", id, clipLine(body, 160))
	}
	rows.Close()

	b.WriteString("\nDUPES (one subject, several facts)\n")
	rows, err = s.db.Query(`SELECT subject, count(*) FROM record WHERE type = 'fact' AND status != 'dead'
		GROUP BY subject HAVING count(*) > 1 ORDER BY count(*) DESC LIMIT ?`, limit)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var subject string
		var n int
		if err := rows.Scan(&subject, &n); err != nil {
			rows.Close()
			return "", err
		}
		fmt.Fprintf(&b, "  %-32s %d\n", subject, n)
	}
	rows.Close()

	b.WriteString("\nOLD OPEN (questions older than 30 days)\n")
	rows, err = s.db.Query(`SELECT b.id, r.slug, coalesce(b.heading,''), b.text FROM block b JOIN record r ON r.id = b.record_id
		WHERE b.kind = 'open' AND r.status != 'dead' AND r.updated_at < ? ORDER BY r.updated_at LIMIT ?`,
		s.nowInt()-30*86400, limit)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id, slug, heading, body string
		if err := rows.Scan(&id, &slug, &heading, &body); err != nil {
			rows.Close()
			return "", err
		}
		fmt.Fprintf(&b, "  %s  %s#%s  %s\n", id, slug, heading, clipLine(body, 120))
	}
	rows.Close()

	if stats, err := s.GardenStats(7); err == nil {
		b.WriteString("\n")
		b.WriteString(formatGardenStats(stats))
		b.WriteString("\n")
	}
	return b.String(), nil
}

func clipLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

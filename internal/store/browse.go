package store

import (
	"fmt"
	"strings"
	"time"

	"notes/internal/text"
)

type BrowseQuery struct {
	Type    string
	Subject string
	Project string
	Status  string
	Since   int64
	Until   int64
	Limit   int
	Offset  int
}

type BrowseRow struct {
	Record
	Blocks int `json:"blocks"`
}

// Browse is the "look, don't search" path: metadata, filters, pagination.
// Recall answers a question; browse answers "what is even in here".
func (s *Store) Browse(q BrowseQuery) ([]BrowseRow, int, error) {
	if q.Type != "" && q.Type != "fact" && q.Type != "thread" && q.Type != "project" && q.Type != "list" {
		return nil, 0, invalid("type must be fact, thread, project or list")
	}
	if q.Status != "" {
		if _, err := validStatus(q.Status); err != nil {
			return nil, 0, err
		}
	}
	if q.Limit < 1 || q.Limit > 100 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}

	where := []string{}
	args := []any{}
	if q.Status == "" {
		where = append(where, `status != 'dead'`)
	} else {
		where = append(where, `status = ?`)
		args = append(args, q.Status)
	}
	if q.Type != "" {
		where = append(where, `type = ?`)
		args = append(args, q.Type)
	}
	if q.Project != "" {
		where = append(where, `coalesce(project,'') = ?`)
		args = append(args, q.Project)
	}
	if q.Subject != "" {
		norm := text.Normalize(q.Subject)
		where = append(where, `(subject = ? OR subject LIKE ?)`)
		args = append(args, norm, norm+"%")
	}
	if q.Since > 0 {
		where = append(where, `coalesce(occurred_at, created_at) >= ?`)
		args = append(args, q.Since)
	}
	if q.Until > 0 {
		where = append(where, `coalesce(occurred_at, created_at) <= ?`)
		args = append(args, q.Until)
	}
	cond := strings.Join(where, " AND ")

	var total int
	if err := s.db.QueryRow(`SELECT count(*) FROM record WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := `SELECT ` + recordCols + `, (SELECT count(*) FROM block b WHERE b.record_id = record.id)
		FROM record WHERE ` + cond + `
		ORDER BY coalesce(occurred_at, created_at) DESC, id DESC LIMIT ? OFFSET ?`
	rows, err := s.db.Query(query, append(args, q.Limit, q.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []BrowseRow
	for rows.Next() {
		var r BrowseRow
		if err := rows.Scan(&r.ID, &r.Type, &r.Subject, &r.Slug, &r.Title, &r.Project, &r.Status,
			&r.Rank, &r.Rev, &r.CreatedAt, &r.UpdatedAt, &r.OccurredAt, &r.AccessedAt, &r.AccessedCount, &r.Blocks); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

func (s *Store) BrowseText(q BrowseQuery) (string, error) {
	rows, total, err := s.Browse(q)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d of %d (offset %d)\n", len(rows), total, q.Offset)
	for _, r := range rows {
		project := r.Project
		if project == "" {
			project = "~"
		}
		when := r.OccurredAt
		if when == 0 {
			when = r.CreatedAt
		}
		subject := r.Subject
		if subject == "" {
			subject = "-"
		}
		fmt.Fprintf(&b, "%-8s %-32s %-20s %-16s %-6s %s %2d blk\n",
			r.ID, clipLine(r.Title, 32), clipLine(subject, 20), project, r.Status,
			time.Unix(when, 0).UTC().Format("2006-01-02"), r.Blocks)
	}
	if total > q.Offset+len(rows) {
		fmt.Fprintf(&b, "next: offset %d\n", q.Offset+len(rows))
	}
	return b.String(), nil
}

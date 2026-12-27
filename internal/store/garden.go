package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Capture is one undistilled dump waiting for the gardener.
type Capture struct {
	ID       int64  `json:"id"`
	At       int64  `json:"at"`
	Text     string `json:"text"`
	Project  string `json:"project,omitempty"`
	ClientID string `json:"client_id,omitempty"`
	Attempts int    `json:"attempts"`
}

// PendingCaptures returns the oldest undistilled dumps, oldest first. The
// gardener processes them one by one so a bad model answer cannot take the
// whole inbox down.
func (s *Store) PendingCaptures(limit int) ([]Capture, error) {
	if limit < 1 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT id, at, text, coalesce(project,''), coalesce(client_id,''), coalesce(attempts,0)
		FROM capture WHERE distilled_at IS NULL ORDER BY at, id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Capture
	for rows.Next() {
		var c Capture
		if err := rows.Scan(&c.ID, &c.At, &c.Text, &c.Project, &c.ClientID, &c.Attempts); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkCaptureDistilled hides a capture from inbox recall and records what the
// gardener decided. The raw dump stays in the table and in capture_fts, just
// like a forgotten record stays in revisions.
func (s *Store) MarkCaptureDistilled(id int64, clientID string, result any) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.nowInt()
	res, err := tx.Exec(`UPDATE capture SET distilled_at = ? WHERE id = ? AND distilled_at IS NULL`, now, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return tx.Commit()
	}
	if err := s.event(tx, "garden.distill", clientID, map[string]any{"capture": id, "result": result}); err != nil {
		return err
	}
	return tx.Commit()
}

// CaptureFailed bumps the attempt counter for a dump that could not be
// distilled and leaves it in the inbox for the next run.
func (s *Store) CaptureFailed(id int64, errMsg string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE capture SET attempts = coalesce(attempts, 0) + 1
		WHERE id = ? AND distilled_at IS NULL`, id); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{"capture": id, "error": errMsg})
	if _, err := tx.Exec(`INSERT INTO event(at, kind, client_id, payload) VALUES(?,?,?,?)`,
		s.nowInt(), "garden.error", "gardener", string(payload)); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordGardenRun writes the summary of one real gardener batch. Dry runs do
// not call it: statistics should describe the background loop, not previews.
func (s *Store) RecordGardenRun(processed, distilled, applied, failed, tokens int, model string) error {
	payload, _ := json.Marshal(map[string]any{
		"processed": processed, "distilled": distilled, "applied": applied,
		"failed": failed, "tokens": tokens, "model": model,
	})
	_, err := s.db.Exec(`INSERT INTO event(at, kind, client_id, payload) VALUES(?,?,?,?)`,
		s.nowInt(), "garden.run", "gardener", string(payload))
	return err
}

// RecordGardenError records a run-level provider failure (not tied to one
// capture, so attempts are not bumped).
func (s *Store) RecordGardenError(errMsg string) error {
	payload, _ := json.Marshal(map[string]any{"error": clipLine(errMsg, 500)})
	_, err := s.db.Exec(`INSERT INTO event(at, kind, client_id, payload) VALUES(?,?,?,?)`,
		s.nowInt(), "garden.error", "gardener", string(payload))
	return err
}

type GardenError struct {
	At      int64  `json:"at"`
	Capture int64  `json:"capture,omitempty"`
	Error   string `json:"error"`
}

type GardenStats struct {
	Days         int           `json:"days"`
	Inbox        int           `json:"inbox"`
	WithAttempts int           `json:"with_attempts"`
	Runs         int           `json:"runs"`
	Processed    int           `json:"processed"`
	Distilled    int           `json:"distilled"`
	Applied      int           `json:"applied"`
	Failed       int           `json:"failed"`
	Tokens       int           `json:"tokens"`
	LastRunAt    int64         `json:"last_run_at,omitempty"`
	Errors       []GardenError `json:"errors,omitempty"`
}

// GardenStats is intentionally event-based: no extra counters to drift from
// what actually happened. Run/error rows are few (one batch a day), so parsing
// the last week in Go is cheap and avoids SQLite JSON-function assumptions.
func (s *Store) GardenStats(days int) (GardenStats, error) {
	if days < 1 || days > 365 {
		days = 7
	}
	st := GardenStats{Days: days}
	if err := s.db.QueryRow(`SELECT count(*), coalesce(sum(CASE WHEN attempts > 0 THEN 1 ELSE 0 END), 0)
		FROM capture WHERE distilled_at IS NULL`).Scan(&st.Inbox, &st.WithAttempts); err != nil {
		return st, err
	}
	since := s.nowInt() - int64(days)*86400
	rows, err := s.db.Query(`SELECT at, kind, payload FROM event
		WHERE kind IN ('garden.run', 'garden.error') AND at >= ? ORDER BY at, id`, since)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	var errs []GardenError
	for rows.Next() {
		var at int64
		var kind, payload string
		if err := rows.Scan(&at, &kind, &payload); err != nil {
			return st, err
		}
		var p struct {
			Processed int    `json:"processed"`
			Distilled int    `json:"distilled"`
			Applied   int    `json:"applied"`
			Failed    int    `json:"failed"`
			Tokens    int    `json:"tokens"`
			Capture   int64  `json:"capture"`
			Error     string `json:"error"`
		}
		_ = json.Unmarshal([]byte(payload), &p)
		switch kind {
		case "garden.run":
			st.Runs++
			st.Processed += p.Processed
			st.Distilled += p.Distilled
			st.Applied += p.Applied
			st.Failed += p.Failed
			st.Tokens += p.Tokens
			if at > st.LastRunAt {
				st.LastRunAt = at
			}
		case "garden.error":
			errs = append(errs, GardenError{At: at, Capture: p.Capture, Error: p.Error})
		}
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	if len(errs) > 5 {
		errs = errs[len(errs)-5:]
	}
	st.Errors = errs
	return st, nil
}

func formatGardenStats(st GardenStats) string {
	var b strings.Builder
	fmt.Fprintf(&b, "GARDENER (%dd): inbox %d (with attempts %d) · runs %d · distilled %d · applied %d · failed %d · tokens %d",
		st.Days, st.Inbox, st.WithAttempts, st.Runs, st.Distilled, st.Applied, st.Failed, st.Tokens)
	if st.LastRunAt > 0 {
		fmt.Fprintf(&b, "\n  last run: %s", time.Unix(st.LastRunAt, 0).Format("2006-01-02 15:04"))
	}
	if len(st.Errors) > 0 {
		b.WriteString("\n  errors (last 5):")
		for _, e := range st.Errors {
			who := ""
			if e.Capture > 0 {
				who = fmt.Sprintf("#%d: ", e.Capture)
			}
			fmt.Fprintf(&b, "\n    %s %s%s", time.Unix(e.At, 0).Format("2006-01-02 15:04"), who, e.Error)
		}
	}
	return b.String()
}

// GardenStatsText is the human/CLI form of GardenStats.
func (s *Store) GardenStatsText(days int) (string, error) {
	st, err := s.GardenStats(days)
	if err != nil {
		return "", err
	}
	return formatGardenStats(st), nil
}

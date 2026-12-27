package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"notes/internal/text"
)

type Record struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	Subject       string `json:"subject,omitempty"`
	Slug          string `json:"slug"`
	Title         string `json:"title"`
	Project       string `json:"project,omitempty"`
	Status        string `json:"status"`
	Rank          int    `json:"rank,omitempty"`
	Rev           int    `json:"rev"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
	OccurredAt    int64  `json:"occurred_at,omitempty"`
	AccessedAt    int64  `json:"accessed_at,omitempty"`
	AccessedCount int    `json:"accessed_count,omitempty"`
}

type Block struct {
	ID       string `json:"id"`
	RecordID string `json:"record_id"`
	Ord      int    `json:"ord"`
	Heading  string `json:"heading,omitempty"`
	Text     string `json:"text"`
	Kind     string `json:"kind"`
}

// ProjectKeys is the closed dictionary. A key outside it is an error with the
// list attached, not a new field: that is the whole defence against the nexus
// schema drift. Order is display order.
var ProjectKeys = []string{"run", "deploy", "secrets", "access", "urls", "gotchas", "never"}

func keyIndex(key string) int {
	for i, k := range ProjectKeys {
		if k == key {
			return i
		}
	}
	return -1
}

func validateProjectKey(key string) error {
	if keyIndex(key) < 0 {
		return invalid("unknown key %q; allowed: %s", key, strings.Join(ProjectKeys, ", "))
	}
	return nil
}

func (s *Store) nowInt() int64 { return s.now().Unix() }

func scanRecord(scan func(...any) error) (Record, error) {
	var r Record
	err := scan(&r.ID, &r.Type, &r.Subject, &r.Slug, &r.Title, &r.Project, &r.Status,
		&r.Rank, &r.Rev, &r.CreatedAt, &r.UpdatedAt, &r.OccurredAt, &r.AccessedAt, &r.AccessedCount)
	return r, err
}

const recordCols = `id, type, coalesce(subject,''), slug, title, coalesce(project,''), status,
	rank, rev, created_at, updated_at, coalesce(occurred_at,0), coalesce(accessed_at,0), accessed_count`

func (s *Store) recordTx(tx *sql.Tx, idOrSlug string) (Record, error) {
	row := tx.QueryRow(`SELECT `+recordCols+` FROM record WHERE id = ? OR slug = ? LIMIT 1`, idOrSlug, idOrSlug)
	r, err := scanRecord(row.Scan)
	if err == sql.ErrNoRows {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) GetRecord(idOrSlug string) (Record, error) {
	row := s.db.QueryRow(`SELECT `+recordCols+` FROM record WHERE id = ? OR slug = ? LIMIT 1`, idOrSlug, idOrSlug)
	r, err := scanRecord(row.Scan)
	if err == sql.ErrNoRows {
		return r, ErrNotFound
	}
	return r, err
}

func insertRecord(tx *sql.Tx, id, typ, subject, slug, title, project string, rank int, now int64) error {
	_, err := tx.Exec(`INSERT INTO record(id, type, subject, slug, title, project, status, rank, rev, created_at, updated_at)
		VALUES(?,?,?,?,?,?, 'live', ?, 1, ?, ?)`, id, typ, nullIfEmpty(subject), slug, title, nullIfEmpty(project), rank, now, now)
	return err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Store) event(tx *sql.Tx, kind, clientID string, payload any) error {
	b, _ := json.Marshal(payload)
	_, err := tx.Exec(`INSERT INTO event(at, kind, client_id, payload) VALUES(?,?,?,?)`, s.nowInt(), kind, clientID, string(b))
	return err
}

func (s *Store) revision(tx *sql.Tx, recordID string, rev int, clientID, patch, reason string) error {
	_, err := tx.Exec(`INSERT INTO revision(record_id, rev, at, client_id, patch, reason) VALUES(?,?,?,?,?,?)`,
		recordID, rev, s.nowInt(), clientID, patch, reason)
	return err
}

// insertBlock writes the block and its search row in one call. Callers are
// always inside a transaction, so FTS cannot drift from block.text.
func insertBlock(tx *sql.Tx, b Block, search string) error {
	res, err := tx.Exec(`INSERT INTO block(id, record_id, ord, heading, text, kind, search)
		VALUES(?,?,?,?,?,?,?)`, b.ID, b.RecordID, b.Ord, nullIfEmpty(b.Heading), b.Text, b.Kind, search)
	if err != nil {
		return err
	}
	rowid, err := res.LastInsertId()
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO block_fts(rowid, search) VALUES(?,?)`, rowid, search)
	return err
}

func updateBlock(tx *sql.Tx, b Block, search string) error {
	if _, err := tx.Exec(`UPDATE block SET heading = ?, text = ?, kind = ?, search = ?,
		embed_vec = NULL, embed_model = NULL, embed_dim = NULL WHERE id = ?`,
		nullIfEmpty(b.Heading), b.Text, b.Kind, search, b.ID); err != nil {
		return err
	}
	var rowid int64
	if err := tx.QueryRow(`SELECT rowid FROM block WHERE id = ?`, b.ID).Scan(&rowid); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM block_fts WHERE rowid = ?`, rowid); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO block_fts(rowid, search) VALUES(?,?)`, rowid, search)
	return err
}

func updateAnchor(tx *sql.Tx, recordID, subject, title string) error {
	var rowid int64
	if err := tx.QueryRow(`SELECT rowid FROM record WHERE id = ?`, recordID).Scan(&rowid); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM anchor_fts WHERE rowid = ?`, rowid); err != nil {
		return err
	}
	anchor := text.Normalize(subject + " " + title)
	_, err := tx.Exec(`INSERT INTO anchor_fts(rowid, anchor) VALUES(?,?)`, rowid, anchor)
	return err
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func validateFact(subject, body string) error {
	words := strings.Fields(text.Normalize(subject))
	if len(words) == 0 {
		return invalid("subject is required")
	}
	if len(words) > 3 {
		return invalid("subject must be 1-3 words, got %d", len(words))
	}
	if runeLen(subject) > 80 {
		return invalid("subject is too long (max 80 characters)")
	}
	if strings.TrimSpace(body) == "" {
		return invalid("text is required")
	}
	if runeLen(body) > 200 {
		return invalid("text is too long (max 200 characters, got %d)", runeLen(body))
	}
	return nil
}

func validateProjectName(p string) (string, error) {
	p = slugify(p)
	if p == "" || p == "n" {
		return "", invalid("project is required")
	}
	return p, nil
}

// Dump is the zero-friction path: anything in, no taxonomy, never rejected
// except for a secret. The gardener distills it later.
func (s *Store) Dump(body, project, clientID string) (int64, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return 0, invalid("text is required")
	}
	if len(body) > 8*1024 {
		return 0, invalid("dump is limited to 8 KB, got %d bytes", len(body))
	}
	if s.secretRejected(body) {
		return 0, invalid("this looks like a secret; store a pointer instead (\"key is in sops ops/secrets.enc.yaml\")")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO capture(at, text, project, client_id) VALUES(?,?,?,?)`,
		s.nowInt(), body, nullIfEmpty(project), clientID)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO capture_fts(rowid, text) VALUES(?, ?)`, id, text.SearchText(body)); err != nil {
		return 0, err
	}
	if err := s.event(tx, "capture.add", clientID, map[string]any{"capture": id, "project": project}); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

type FactResult struct {
	Record  Record `json:"record"`
	Similar []Hit  `json:"similar,omitempty"`
}

// RememberFact writes one thought and returns the three nearest facts. The
// near-duplicate warning is the cheap version of review: the agent sees it
// immediately, while the context that produced it is still alive.
func (s *Store) RememberFact(subject, body, project string, rank int, clientID string) (*FactResult, error) {
	if err := validateFact(subject, body); err != nil {
		return nil, err
	}
	if s.secretRejected(body) || s.secretRejected(subject) {
		return nil, invalid("this looks like a secret; store a pointer instead")
	}
	if project != "" {
		p, err := validateProjectName(project)
		if err != nil {
			return nil, err
		}
		project = p
	}
	normSubject := text.Normalize(subject)

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	id, err := s.nextID(tx, "f")
	if err != nil {
		return nil, err
	}
	slug, err := s.uniqueSlug(tx, "fact", slugify(subject))
	if err != nil {
		return nil, err
	}
	now := s.nowInt()
	if err := insertRecord(tx, id, "fact", normSubject, slug, subject, project, rank, now); err != nil {
		return nil, err
	}
	block := Block{ID: id + ".0", RecordID: id, Ord: 0, Heading: subject, Text: body, Kind: "body"}
	if err := insertBlock(tx, block, text.SearchText(subject, subject, body)); err != nil {
		return nil, err
	}
	if err := updateAnchor(tx, id, normSubject, subject); err != nil {
		return nil, err
	}
	if err := s.revision(tx, id, 1, clientID, `{"create":true}`, "remember_fact"); err != nil {
		return nil, err
	}
	if err := s.event(tx, "record.create", clientID, map[string]any{"id": id, "type": "fact"}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	rec, err := s.GetRecord(id)
	if err != nil {
		return nil, err
	}
	out := &FactResult{Record: rec}
	out.Similar = s.similarFacts(id, subject, body)
	return out, nil
}

// similarFacts looks for duplicates twice: by anchor, then by the fact's own
// text. The second pass catches the same thought filed under another subject,
// which is exactly what vectors and FTS are for. SkipTouch matters: nobody
// read those records, so their access stats must not move.
func (s *Store) similarFacts(id, subject, body string) []Hit {
	var out []Hit
	seen := map[string]bool{id: true}
	for _, query := range []string{subject, body} {
		if strings.TrimSpace(query) == "" {
			continue
		}
		res, err := s.Recall(RecallQuery{Query: query, Type: "fact", K: 4, Budget: 400, SkipTouch: true})
		if err != nil {
			continue // advisory: a failure here must not lose the write
		}
		for _, h := range res.Hits {
			if seen[h.RecordID] {
				continue
			}
			seen[h.RecordID] = true
			out = append(out, h)
			if len(out) == 3 {
				return out
			}
		}
	}
	return out
}

// ProjectSet upserts one kv row and its derived search block. Project memory
// is read whole as a resource, but must still be findable by "where is X".
func (s *Store) ProjectSet(project, key, value, clientID string) (Record, bool, error) {
	name, err := validateProjectName(project)
	if err != nil {
		return Record{}, false, err
	}
	if err := validateProjectKey(key); err != nil {
		return Record{}, false, err
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return Record{}, false, invalid("value is required")
	}
	if runeLen(value) > 120 {
		return Record{}, false, invalid("value is too long (max 120 characters, got %d)", runeLen(value))
	}
	if s.secretRejected(value) {
		return Record{}, false, invalid("this looks like a secret; store a pointer instead")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return Record{}, false, err
	}
	defer tx.Rollback()

	var recID string
	var rev int
	rec, err := s.findByKindAndName(tx, "project", name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Record{}, false, err
	}
	created := false
	now := s.nowInt()
	if errors.Is(err, ErrNotFound) || rec.Status == "dead" {
		created = true
		recID, err = s.nextID(tx, "p")
		if err != nil {
			return Record{}, false, err
		}
		slug, err := s.uniqueSlug(tx, "project", name)
		if err != nil {
			return Record{}, false, err
		}
		// The subject is the searchable form ("nade factory"), the slug and
		// title keep the human spelling ("nade-factory").
		if err := insertRecord(tx, recID, "project", text.Normalize(name), slug, name, name, 0, now); err != nil {
			return Record{}, false, err
		}
		if err := updateAnchor(tx, recID, text.Normalize(name), name); err != nil {
			return Record{}, false, err
		}
		if err := s.event(tx, "record.create", clientID, map[string]any{"id": recID, "type": "project"}); err != nil {
			return Record{}, false, err
		}
	} else {
		recID, rev = rec.ID, rec.Rev
	}

	// The block is the only copy: its text feeds FTS and vectors, so there is
	// no second kv row that could drift from it.
	blockID := fmt.Sprintf("%s.kv.%s", recID, key)
	var old string
	err = tx.QueryRow(`SELECT text FROM block WHERE id = ?`, blockID).Scan(&old)
	changed := err == sql.ErrNoRows || old != value
	if err != nil && err != sql.ErrNoRows {
		return Record{}, false, err
	}

	if changed {
		ord := 1000 + keyIndex(key)
		b := Block{ID: blockID, RecordID: recID, Ord: ord, Heading: key, Text: value, Kind: "kv"}
		search := text.SearchText(name, key, value)
		var exists int
		if err := tx.QueryRow(`SELECT count(*) FROM block WHERE id = ?`, blockID).Scan(&exists); err != nil {
			return Record{}, false, err
		}
		if exists == 0 {
			err = insertBlock(tx, b, search)
		} else {
			err = updateBlock(tx, b, search)
		}
		if err != nil {
			return Record{}, false, err
		}
		if _, err := tx.Exec(`UPDATE record SET rev = rev + 1, updated_at = ? WHERE id = ?`, now, recID); err != nil {
			return Record{}, false, err
		}
		patch, _ := json.Marshal(map[string]string{"kv." + key: value})
		if err := s.revision(tx, recID, rev+1, clientID, string(patch), "project_set"); err != nil {
			return Record{}, false, err
		}
		if err := s.event(tx, "record.revise", clientID, map[string]any{"id": recID, "key": key}); err != nil {
			return Record{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Record{}, false, err
	}
	s.dropVectorCache() // kv blocks were rewritten; cached vectors are stale
	rec, err = s.GetRecord(recID)
	return rec, changed || created, err
}

// Revise applies a whitelisted patch. Unknown fields are rejected so a typo
// from the model is a 400 with a reason, not a silent no-op.
func (s *Store) Revise(idOrSlug string, rev int, patch json.RawMessage, reason, clientID string) (Record, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return Record{}, invalid("reason is required")
	}
	if len(bytes.TrimSpace(patch)) == 0 {
		return Record{}, invalid("patch is required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()

	var rec Record
	row := tx.QueryRow(`SELECT `+recordCols+` FROM record WHERE id = ? OR slug = ? LIMIT 1`, idOrSlug, idOrSlug)
	rec, err = scanRecord(row.Scan)
	if err == sql.ErrNoRows {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, err
	}
	if rec.Rev != rev {
		return Record{}, ErrConflict
	}
	if rec.Status == "dead" {
		return Record{}, invalid("record is dead; nothing to revise")
	}
	now := s.nowInt()

	switch rec.Type {
	case "fact":
		var p struct {
			Subject    *string `json:"subject"`
			Text       *string `json:"text"`
			Project    *string `json:"project"`
			Rank       *int    `json:"rank"`
			Status     *string `json:"status"`
			OccurredAt *int64  `json:"occurred_at"`
		}
		if err := strictJSON(patch, &p); err != nil {
			return Record{}, err
		}
		subject, body := rec.Subject, ""
		var b Block
		if err := tx.QueryRow(`SELECT id, ord, coalesce(heading,''), text, kind FROM block WHERE record_id = ? ORDER BY ord LIMIT 1`, rec.ID).
			Scan(&b.ID, &b.Ord, &b.Heading, &b.Text, &b.Kind); err != nil {
			return Record{}, err
		}
		b.RecordID = rec.ID
		body = b.Text
		display := b.Heading
		if p.Subject != nil {
			display = strings.TrimSpace(*p.Subject)
			subject = text.Normalize(display)
		}
		if p.Text != nil {
			body = *p.Text
		}
		if err := validateFact(subject, body); err != nil {
			return Record{}, err
		}
		if s.secretRejected(body) {
			return Record{}, invalid("this looks like a secret; store a pointer instead")
		}
		title := display
		project := rec.Project
		status := rec.Status
		rank := rec.Rank
		if p.Project != nil {
			if *p.Project == "" || *p.Project == "~" {
				project = ""
			} else if project, err = validateProjectName(*p.Project); err != nil {
				return Record{}, err
			}
		}
		if p.Status != nil {
			if status, err = validStatus(*p.Status); err != nil {
				return Record{}, err
			}
		}
		if p.Rank != nil {
			rank = *p.Rank
		}
		occurred := rec.OccurredAt
		if p.OccurredAt != nil {
			if *p.OccurredAt < 0 {
				return Record{}, invalid("occurred_at must be unix seconds")
			}
			occurred = *p.OccurredAt
		}
		b.Heading = display
		b.Text = body
		if _, err := tx.Exec(`UPDATE record SET subject = ?, title = ?, project = ?, status = ?, rank = ?,
			occurred_at = ?, rev = rev + 1, updated_at = ? WHERE id = ?`,
			nullIfEmpty(subject), title, nullIfEmpty(project), status, rank, nullInt(occurred), now, rec.ID); err != nil {
			return Record{}, err
		}
		if err := updateBlock(tx, b, text.SearchText(subject, display, body)); err != nil {
			return Record{}, err
		}
		if err := updateAnchor(tx, rec.ID, subject, title); err != nil {
			return Record{}, err
		}

	case "project":
		var p struct {
			KV     map[string]string `json:"kv"`
			Rank   *int              `json:"rank"`
			Status *string           `json:"status"`
		}
		if err := strictJSON(patch, &p); err != nil {
			return Record{}, err
		}
		if len(p.KV) == 0 && p.Rank == nil && p.Status == nil {
			return Record{}, invalid("patch has no changes")
		}
		for key, value := range p.KV {
			if err := validateProjectKey(key); err != nil {
				return Record{}, err
			}
			value = strings.TrimSpace(value)
			if runeLen(value) > 120 {
				return Record{}, invalid("value for %q is too long (max 120)", key)
			}
			if s.secretRejected(value) {
				return Record{}, invalid("value for %q looks like a secret", key)
			}
			b := Block{ID: rec.ID + ".kv." + key, RecordID: rec.ID, Ord: 1000 + keyIndex(key),
				Heading: key, Text: value, Kind: "kv"}
			search := text.SearchText(rec.Title, key, value)
			var exists int
			if err := tx.QueryRow(`SELECT count(*) FROM block WHERE id = ?`, b.ID).Scan(&exists); err != nil {
				return Record{}, err
			}
			if exists == 0 {
				err = insertBlock(tx, b, search)
			} else {
				err = updateBlock(tx, b, search)
			}
			if err != nil {
				return Record{}, err
			}
		}
		if p.Status != nil {
			if _, err := validStatus(*p.Status); err != nil {
				return Record{}, err
			}
		}
		rank, status := rec.Rank, rec.Status
		if p.Rank != nil {
			rank = *p.Rank
		}
		if p.Status != nil {
			status = *p.Status
		}
		if _, err := tx.Exec(`UPDATE record SET rank = ?, status = ?, rev = rev + 1, updated_at = ? WHERE id = ?`,
			rank, status, now, rec.ID); err != nil {
			return Record{}, err
		}

	case "thread":
		var p struct {
			Title      *string `json:"title"`
			Subject    *string `json:"subject"`
			Project    *string `json:"project"`
			Rank       *int    `json:"rank"`
			Status     *string `json:"status"`
			OccurredAt *int64  `json:"occurred_at"`
		}
		if err := strictJSON(patch, &p); err != nil {
			return Record{}, err
		}
		if p.Title == nil && p.Subject == nil && p.Project == nil && p.Rank == nil && p.Status == nil && p.OccurredAt == nil {
			return Record{}, invalid("patch has no changes")
		}
		title, subject, project := rec.Title, rec.Subject, rec.Project
		status, rank, occurred := rec.Status, rec.Rank, rec.OccurredAt
		if p.Title != nil {
			title = strings.TrimSpace(*p.Title)
			if title == "" {
				return Record{}, invalid("title cannot be empty")
			}
			if runeLen(title) > 200 {
				return Record{}, invalid("title is too long (max 200)")
			}
		}
		if p.Subject != nil {
			subject = text.Normalize(*p.Subject)
			if subject != "" {
				if words := strings.Fields(subject); len(words) > 3 {
					return Record{}, invalid("subject must be 1-3 words")
				}
				if runeLen(subject) > 80 {
					return Record{}, invalid("subject is too long (max 80)")
				}
			}
		}
		if p.Project != nil {
			if *p.Project == "" || *p.Project == "~" {
				project = ""
			} else if project, err = validateProjectName(*p.Project); err != nil {
				return Record{}, err
			}
		}
		if p.Status != nil {
			if status, err = validStatus(*p.Status); err != nil {
				return Record{}, err
			}
		}
		if p.Rank != nil {
			rank = *p.Rank
		}
		if p.OccurredAt != nil {
			if *p.OccurredAt < 0 {
				return Record{}, invalid("occurred_at must be unix seconds")
			}
			occurred = *p.OccurredAt
		}
		if _, err := tx.Exec(`UPDATE record SET title = ?, subject = ?, project = ?, status = ?, rank = ?,
			occurred_at = ?, rev = rev + 1, updated_at = ? WHERE id = ?`,
			title, nullIfEmpty(subject), nullIfEmpty(project), status, rank, nullInt(occurred), now, rec.ID); err != nil {
			return Record{}, err
		}
		if err := updateAnchor(tx, rec.ID, subject, title); err != nil {
			return Record{}, err
		}
		rows, err := tx.Query(`SELECT id, record_id, ord, coalesce(heading,''), text, kind
			FROM block WHERE record_id = ? ORDER BY ord`, rec.ID)
		if err != nil {
			return Record{}, err
		}
		var blocks []Block
		for rows.Next() {
			var b Block
			if err := rows.Scan(&b.ID, &b.RecordID, &b.Ord, &b.Heading, &b.Text, &b.Kind); err != nil {
				rows.Close()
				return Record{}, err
			}
			blocks = append(blocks, b)
		}
		rows.Close()
		for _, b := range blocks {
			if err := updateBlock(tx, b, text.SearchText(title, subject, b.Heading, b.Text)); err != nil {
				return Record{}, err
			}
		}

	default:
		return Record{}, invalid("revise does not support %s", rec.Type)
	}

	if err := s.revision(tx, rec.ID, rec.Rev+1, clientID, string(patch), reason); err != nil {
		return Record{}, err
	}
	if err := s.event(tx, "record.revise", clientID, map[string]any{"id": rec.ID, "rev": rec.Rev + 1}); err != nil {
		return Record{}, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, err
	}
	s.dropVectorCache() // text or status changed: metadata and vectors moved
	return s.GetRecord(rec.ID)
}

func validStatus(s string) (string, error) {
	switch s {
	case "live", "open", "done", "dead":
		return s, nil
	}
	return "", invalid("status must be live, open, done or dead")
}

func strictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalid("patch: %v", err)
	}
	return nil
}

// Forget is soft: status=dead, everything stays for the backup and for
// "why did I think that". Physical deletion is never a tool.
func (s *Store) Forget(idOrSlug, reason, clientID string) (Record, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return Record{}, invalid("reason is required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT `+recordCols+` FROM record WHERE id = ? OR slug = ? LIMIT 1`, idOrSlug, idOrSlug)
	rec, err := scanRecord(row.Scan)
	if err == sql.ErrNoRows {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, err
	}
	if rec.Status == "dead" {
		return rec, nil
	}
	if _, err := tx.Exec(`UPDATE record SET status = 'dead', rev = rev + 1, updated_at = ? WHERE id = ?`, s.nowInt(), rec.ID); err != nil {
		return Record{}, err
	}
	if err := s.revision(tx, rec.ID, rec.Rev+1, clientID, `{"status":"dead"}`, reason); err != nil {
		return Record{}, err
	}
	if err := s.event(tx, "record.forget", clientID, map[string]any{"id": rec.ID, "reason": reason}); err != nil {
		return Record{}, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, err
	}
	s.dropVectorCache() // text or status changed: metadata and vectors moved
	return s.GetRecord(rec.ID)
}

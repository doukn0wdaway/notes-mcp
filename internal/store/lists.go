package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"notes/internal/text"
)

type ListItem struct {
	ID      string `json:"id"`
	ListID  string `json:"list_id"`
	Title   string `json:"title"`
	State   string `json:"state"`
	AddedAt int64  `json:"added_at"`
	DoneAt  int64  `json:"done_at,omitempty"`
	Rating  int    `json:"rating,omitempty"`
	Note    string `json:"note,omitempty"`
	Attrs   string `json:"attrs,omitempty"`
}

var listStates = map[string]bool{"want": true, "active": true, "done": true, "dropped": true}

// ListAdd writes an item and dedups by normalized title inside the list. A
// duplicate returns the existing item: "already exists" is more useful than a second
// entry the agent will never notice.
func (s *Store) ListAdd(list, title, state string, rating int, note, project string, attrs map[string]any, clientID string) (*ListItem, bool, error) {
	list = strings.TrimSpace(list)
	title = strings.TrimSpace(title)
	if list == "" || title == "" {
		return nil, false, invalid("list and title are required")
	}
	if runeLen(title) > 120 {
		return nil, false, invalid("title is too long (max 120)")
	}
	if runeLen(note) > 300 {
		return nil, false, invalid("note is too long (max 300)")
	}
	if state == "" {
		state = "want"
	}
	if !listStates[state] {
		return nil, false, invalid("state must be want, active, done or dropped")
	}
	if rating < 0 || rating > 10 {
		return nil, false, invalid("rating must be 0-10")
	}
	norm := text.Normalize(title)
	if norm == "" {
		return nil, false, invalid("title has no letters or digits")
	}
	if project != "" {
		p, err := validateProjectName(project)
		if err != nil {
			return nil, false, err
		}
		project = p
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()

	var recID string
	now := s.nowInt()
	rec, err := s.findByKindAndName(tx, "list", list)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	recID = rec.ID
	if errors.Is(err, ErrNotFound) || rec.Status == "dead" {
		// A forgotten list keeps its slug, so bring up a new one next to it
		// instead of writing into a record nobody reads anymore.
		recID, err = s.createList(tx, list, project, now, clientID)
		if err != nil {
			return nil, false, err
		}
	}

	var existing ListItem
	err = tx.QueryRow(`SELECT id, list_id, title, state, added_at, coalesce(done_at,0), coalesce(rating,0), coalesce(note,''), coalesce(attrs,'')
		FROM list_item WHERE list_id = ? AND norm = ?`, recID, norm).
		Scan(&existing.ID, &existing.ListID, &existing.Title, &existing.State, &existing.AddedAt,
			&existing.DoneAt, &existing.Rating, &existing.Note, &existing.Attrs)
	if err == nil {
		return &existing, false, tx.Commit()
	}
	if err != sql.ErrNoRows {
		return nil, false, err
	}

	attrsJSON := ""
	if len(attrs) > 0 {
		b, err := json.Marshal(attrs)
		if err != nil {
			return nil, false, invalid("attrs: %v", err)
		}
		attrsJSON = string(b)
	}
	// The one typed list contract: people. aliases + a unique telegram_id.
	if slugify(list) == "people" {
		if err := validatePerson(tx, recID, attrs); err != nil {
			return nil, false, err
		}
	}

	seq, err := s.nextSeq(tx, recID+"i")
	if err != nil {
		return nil, false, err
	}
	item := &ListItem{
		ID:      fmt.Sprintf("%s.i%03d", recID, seq),
		ListID:  recID,
		Title:   title,
		State:   state,
		AddedAt: now,
		Rating:  rating,
		Note:    note,
		Attrs:   attrsJSON,
	}
	if state == "done" {
		item.DoneAt = now
	}
	res, err := tx.Exec(`INSERT INTO list_item(id, list_id, title, norm, state, added_at, done_at, rating, note, attrs)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, item.ID, item.ListID, item.Title, norm, item.State, item.AddedAt,
		nullInt(int64(item.DoneAt)), nullInt(int64(item.Rating)), nullIfEmpty(item.Note), nullIfEmpty(item.Attrs))
	if err != nil {
		return nil, false, err
	}
	// The item's own FTS row: lists have no blocks, so recall would never see
	// a film or a contact without it.
	rowid, err := res.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(`INSERT INTO item_fts(rowid, search) VALUES(?,?)`, rowid, text.SearchText(item.Title, item.Note)); err != nil {
		return nil, false, err
	}
	if err := s.bumpRecord(tx, recID, clientID, "list_add", map[string]string{"item": item.ID}); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return item, true, nil
}

// ListSet changes state, rating or note. Leaving done clears done_at; entering
// done stamps it. The date is the point of the tool, so it is never optional.
func (s *Store) ListSet(item string, title, state *string, rating *int, note *string, clientID string) (*ListItem, error) {
	item = strings.TrimSpace(item)
	if item == "" {
		return nil, invalid("item is required")
	}
	if state != nil && !listStates[*state] {
		return nil, invalid("state must be want, active, done or dropped")
	}
	if rating != nil && (*rating < 0 || *rating > 10) {
		return nil, invalid("rating must be 0-10")
	}
	if note != nil && runeLen(*note) > 300 {
		return nil, invalid("note is too long (max 300)")
	}
	if title != nil {
		*title = strings.TrimSpace(*title)
		if *title == "" || runeLen(*title) > 120 {
			return nil, invalid("title must be 1-120 characters")
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var it ListItem
	err = tx.QueryRow(`SELECT id, list_id, title, state, added_at, coalesce(done_at,0), coalesce(rating,0), coalesce(note,''), coalesce(attrs,'')
		FROM list_item WHERE id = ?`, item).
		Scan(&it.ID, &it.ListID, &it.Title, &it.State, &it.AddedAt, &it.DoneAt, &it.Rating, &it.Note, &it.Attrs)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	now := s.nowInt()
	if title != nil {
		norm := text.Normalize(*title)
		var clash int
		if err := tx.QueryRow(`SELECT count(*) FROM list_item WHERE list_id = ? AND norm = ? AND id != ?`,
			it.ListID, norm, it.ID).Scan(&clash); err != nil {
			return nil, err
		}
		if clash > 0 {
			return nil, invalid("another item in this list already has that title")
		}
		it.Title = *title
		if _, err := tx.Exec(`UPDATE list_item SET title = ?, norm = ? WHERE id = ?`, it.Title, norm, it.ID); err != nil {
			return nil, err
		}
	}
	if state != nil {
		it.State = *state
		if it.State == "done" {
			if it.DoneAt == 0 {
				it.DoneAt = now
			}
		} else {
			it.DoneAt = 0
		}
	}
	if rating != nil {
		it.Rating = *rating
	}
	if note != nil {
		it.Note = *note
	}
	if _, err := tx.Exec(`UPDATE list_item SET state = ?, done_at = ?, rating = ?, note = ? WHERE id = ?`,
		it.State, nullInt(int64(it.DoneAt)), nullInt(int64(it.Rating)), nullIfEmpty(it.Note), it.ID); err != nil {
		return nil, err
	}
	var rowid int64
	if err := tx.QueryRow(`SELECT rowid FROM list_item WHERE id = ?`, it.ID).Scan(&rowid); err != nil {
		return nil, err
	}
	search := text.SearchText(it.Title, it.Note)
	res, err := tx.Exec(`UPDATE item_fts SET search = ? WHERE rowid = ?`, search, rowid)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := tx.Exec(`INSERT INTO item_fts(rowid, search) VALUES(?,?)`, rowid, search); err != nil {
			return nil, err
		}
	}
	if err := s.bumpRecord(tx, it.ListID, clientID, "list_set", map[string]string{"item": it.ID, "state": it.State}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &it, nil
}

// ListByName resolves a list record by name or slug.
func (s *Store) ListByName(name string) (Record, error) {
	rec, err := s.findByKindAndName(s.db, "list", name)
	if errors.Is(err, ErrNotFound) {
		return rec, invalid("list %q not found", name)
	}
	if err == nil && rec.Status == "dead" {
		return rec, invalid("list %q is forgotten", name)
	}
	return rec, err
}

// ListItemsByName resolves the list by name or slug. Dropped items are hidden
// unless explicitly asked for: that is the soft-delete state.
func (s *Store) ListItemsByName(list, state string) ([]ListItem, error) {
	rec, err := s.ListByName(list)
	if err != nil {
		return nil, err
	}
	recID := rec.ID
	query := `SELECT id, list_id, title, state, added_at, coalesce(done_at,0), coalesce(rating,0), coalesce(note,''), coalesce(attrs,'')
		FROM list_item WHERE list_id = ?`
	args := []any{recID}
	if state != "" {
		if !listStates[state] {
			return nil, invalid("state must be want, active, done or dropped")
		}
		query += ` AND state = ?`
		args = append(args, state)
	} else {
		query += ` AND state != 'dropped'`
	}
	query += ` ORDER BY CASE state WHEN 'active' THEN 0 WHEN 'want' THEN 1 WHEN 'done' THEN 2 ELSE 3 END, added_at`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ListItem
	for rows.Next() {
		var it ListItem
		if err := rows.Scan(&it.ID, &it.ListID, &it.Title, &it.State, &it.AddedAt, &it.DoneAt, &it.Rating, &it.Note, &it.Attrs); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) ListItems(listID string) ([]ListItem, error) {
	rows, err := s.db.Query(`SELECT id, list_id, title, state, added_at, coalesce(done_at,0), coalesce(rating,0), coalesce(note,''), coalesce(attrs,'')
		FROM list_item WHERE list_id = ?
		ORDER BY CASE state WHEN 'active' THEN 0 WHEN 'want' THEN 1 WHEN 'done' THEN 2 ELSE 3 END, added_at`, listID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ListItem
	for rows.Next() {
		var it ListItem
		if err := rows.Scan(&it.ID, &it.ListID, &it.Title, &it.State, &it.AddedAt, &it.DoneAt, &it.Rating, &it.Note, &it.Attrs); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func validatePerson(tx *sql.Tx, listID string, attrs map[string]any) error {
	if len(attrs) == 0 {
		return invalid(`list "people" requires attrs: {"telegram_id": ..., "aliases": [...]}`)
	}
	tg, ok := attrs["telegram_id"]
	if !ok {
		return invalid(`people item requires attrs.telegram_id`)
	}
	tgStr := fmt.Sprint(tg)
	if tgStr == "" {
		return invalid("attrs.telegram_id is empty")
	}
	if aliases, ok := attrs["aliases"]; ok {
		if _, ok := aliases.([]any); !ok {
			return invalid("attrs.aliases must be an array of strings")
		}
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM list_item WHERE list_id = ? AND CAST(json_extract(attrs, '$.telegram_id') AS TEXT) = ?`,
		listID, tgStr).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return invalid("telegram_id %s is already in people", tgStr)
	}
	return nil
}

func (s *Store) nextSeq(tx *sql.Tx, key string) (int, error) {
	if _, err := tx.Exec(`INSERT INTO counter(name, value) VALUES(?, 0) ON CONFLICT(name) DO NOTHING`, key); err != nil {
		return 0, err
	}
	var v int
	if err := tx.QueryRow(`SELECT value FROM counter WHERE name = ?`, key).Scan(&v); err != nil {
		return 0, err
	}
	v++
	if _, err := tx.Exec(`UPDATE counter SET value = ? WHERE name = ?`, v, key); err != nil {
		return 0, err
	}
	return v, nil
}

func (s *Store) bumpRecord(tx *sql.Tx, recordID, clientID, reason string, patch map[string]string) error {
	now := s.nowInt()
	var rev int
	if err := tx.QueryRow(`SELECT rev FROM record WHERE id = ?`, recordID).Scan(&rev); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE record SET rev = rev + 1, updated_at = ? WHERE id = ?`, now, recordID); err != nil {
		return err
	}
	b, _ := json.Marshal(patch)
	if err := s.revision(tx, recordID, rev+1, clientID, string(b), reason); err != nil {
		return err
	}
	return s.event(tx, "record.revise", clientID, map[string]any{"id": recordID, "reason": reason})
}

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func (s *Store) createList(tx *sql.Tx, list, project string, now int64, clientID string) (string, error) {
	id, err := s.nextID(tx, "l")
	if err != nil {
		return "", err
	}
	slug, err := s.uniqueSlug(tx, "list", slugify(list))
	if err != nil {
		return "", err
	}
	if err := insertRecord(tx, id, "list", text.Normalize(list), slug, list, project, 0, now); err != nil {
		return "", err
	}
	if err := updateAnchor(tx, id, text.Normalize(list), list); err != nil {
		return "", err
	}
	if err := s.event(tx, "record.create", clientID, map[string]any{"id": id, "type": "list"}); err != nil {
		return "", err
	}
	return id, nil
}

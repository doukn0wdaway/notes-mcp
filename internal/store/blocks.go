package store

import (
	"database/sql"
	"encoding/json"
	"strings"

	"notes/internal/text"
)

// BlockEdit rewrites one block of a thread. The old text goes into the
// revision log, so "nothing is physically erased" stays true at the record
// level even though the block itself is updated in place.
func (s *Store) BlockEdit(record string, ord int, body, clientID string) (*Block, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, invalid("text is required")
	}
	if runeLen(body) > 500 {
		return nil, invalid("block is too long (max 500 characters, got %d)", runeLen(body))
	}
	if s.secretRejected(body) {
		return nil, invalid("this looks like a secret; store a pointer instead")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rec, err := s.recordTx(tx, record)
	if err == ErrNotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if rec.Type != "thread" {
		return nil, invalid("block edits apply to thread records; use revise for %s", rec.Type)
	}
	var b Block
	var old string
	err = tx.QueryRow(`SELECT id, record_id, ord, coalesce(heading,''), text, kind
		FROM block WHERE record_id = ? AND ord = ?`, rec.ID, ord).
		Scan(&b.ID, &b.RecordID, &b.Ord, &b.Heading, &b.Text, &b.Kind)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	old = b.Text
	b.Text = body
	if err := updateBlock(tx, b, text.SearchText(rec.Title, rec.Subject, b.Heading, body)); err != nil {
		return nil, err
	}
	patch, _ := json.Marshal(map[string]string{"block": b.ID, "old": old, "new": body})
	if err := s.bumpRecordPatch(tx, rec.ID, clientID, "block_edit", string(patch)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.dropVectorCache() // this block's vector was cleared for re-embedding
	return &b, nil
}

// BlockDelete removes one block. The thread must keep at least one block:
// an empty thread is a record with no body, which recall cannot show.
func (s *Store) BlockDelete(record string, ord int, clientID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rec, err := s.recordTx(tx, record)
	if err == ErrNotFound {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if rec.Type != "thread" {
		return invalid("block edits apply to thread records; use forget for %s", rec.Type)
	}
	var count int
	if err := tx.QueryRow(`SELECT count(*) FROM block WHERE record_id = ?`, rec.ID).Scan(&count); err != nil {
		return err
	}
	if count <= 1 {
		return invalid("cannot delete the last block; forget the thread instead")
	}
	var rowid int64
	var b Block
	err = tx.QueryRow(`SELECT rowid, id, ord, coalesce(heading,''), text FROM block WHERE record_id = ? AND ord = ?`, rec.ID, ord).
		Scan(&rowid, &b.ID, &b.Ord, &b.Heading, &b.Text)
	if err == sql.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM block_fts WHERE rowid = ?`, rowid); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM block WHERE id = ?`, b.ID); err != nil {
		return err
	}
	patch, _ := json.Marshal(map[string]string{"deleted": b.ID, "heading": b.Heading, "text": b.Text})
	if err := s.bumpRecordPatch(tx, rec.ID, clientID, "block_delete", string(patch)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.dropVectorCache() // the cached rowid no longer exists
	return nil
}

func (s *Store) bumpRecordPatch(tx *sql.Tx, recordID, clientID, reason, patch string) error {
	now := s.nowInt()
	var rev int
	if err := tx.QueryRow(`SELECT rev FROM record WHERE id = ?`, recordID).Scan(&rev); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE record SET rev = rev + 1, updated_at = ? WHERE id = ?`, now, recordID); err != nil {
		return err
	}
	if err := s.revision(tx, recordID, rev+1, clientID, patch, reason); err != nil {
		return err
	}
	return s.event(tx, "record.revise", clientID, map[string]any{"id": recordID, "reason": reason})
}

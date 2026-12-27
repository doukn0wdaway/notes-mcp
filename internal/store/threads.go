package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"notes/internal/text"
)

type ThreadResult struct {
	Record Record `json:"record"`
	Block  Block  `json:"block"`
}

// ThreadAppend adds one block to a thread, creating the thread on
// first use. Append-only: there is no "edit a block" tool, corrections go
// through revise on the record or a new block.
func (s *Store) ThreadAppend(thread, heading, body, project, subject, clientID string) (*ThreadResult, error) {
	thread = strings.TrimSpace(thread)
	heading = strings.TrimSpace(heading)
	body = strings.TrimSpace(body)
	if thread == "" {
		return nil, invalid("thread is required")
	}
	if runeLen(thread) > 120 {
		return nil, invalid("thread name is too long (max 120)")
	}
	if body == "" {
		return nil, invalid("text is required")
	}
	if runeLen(body) > 500 {
		return nil, invalid("block is too long (max 500 characters, got %d)", runeLen(body))
	}
	if runeLen(heading) > 120 {
		return nil, invalid("heading is too long (max 120)")
	}
	if s.secretRejected(body) {
		return nil, invalid("this looks like a secret; store a pointer instead")
	}
	if project != "" {
		p, err := validateProjectName(project)
		if err != nil {
			return nil, err
		}
		project = p
	}
	subj := text.Normalize(thread)
	if subject != "" {
		words := strings.Fields(text.Normalize(subject))
		if len(words) == 0 || len(words) > 3 {
			return nil, invalid("subject must be 1-3 words")
		}
		if runeLen(subject) > 80 {
			return nil, invalid("subject is too long (max 80)")
		}
		subj = text.Normalize(subject)
	}
	kind := "body"
	if strings.HasSuffix(heading, "?") {
		kind = "open"
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	now := s.nowInt()
	rec, err := s.findByKindAndName(tx, "thread", thread)
	switch {
	case errors.Is(err, ErrNotFound):
		id, err := s.nextID(tx, "r")
		if err != nil {
			return nil, err
		}
		slug, err := s.uniqueSlug(tx, "thread", slugify(thread))
		if err != nil {
			return nil, err
		}
		if err := insertRecord(tx, id, "thread", subj, slug, thread, project, 0, now); err != nil {
			return nil, err
		}
		if err := updateAnchor(tx, id, subj, thread); err != nil {
			return nil, err
		}
		if err := s.event(tx, "record.create", clientID, map[string]any{"id": id, "type": "thread"}); err != nil {
			return nil, err
		}
		rec, err = s.recordTx(tx, id)
		if err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	}
	if rec.Status == "dead" {
		return nil, invalid("thread is dead; start a new one")
	}

	var ord int
	if err := tx.QueryRow(`SELECT coalesce(max(ord), 0) + 1 FROM block WHERE record_id = ?`, rec.ID).Scan(&ord); err != nil {
		return nil, err
	}
	block := Block{
		ID:       fmt.Sprintf("%s.%d", rec.ID, ord),
		RecordID: rec.ID,
		Ord:      ord,
		Heading:  heading,
		Text:     body,
		Kind:     kind,
	}
	if err := insertBlock(tx, block, text.SearchText(rec.Title, heading, body)); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE record SET rev = rev + 1, updated_at = ? WHERE id = ?`, now, rec.ID); err != nil {
		return nil, err
	}
	patch, _ := json.Marshal(map[string]string{"append": block.ID})
	if err := s.revision(tx, rec.ID, rec.Rev+1, clientID, string(patch), "thread_append"); err != nil {
		return nil, err
	}
	if err := s.event(tx, "record.revise", clientID, map[string]any{"id": rec.ID, "block": block.ID}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	rec, err = s.GetRecord(rec.ID)
	if err != nil {
		return nil, err
	}
	return &ThreadResult{Record: rec, Block: block}, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

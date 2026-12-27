package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"notes/internal/text"
)

type RecallQuery struct {
	Query          string
	Type           string
	Project        string
	Status         string
	Since          int64
	Until          int64
	K              int
	Budget         int
	ClientID       string
	DefaultProject string
	// SkipTouch is for advisory lookups (duplicate detection): they must not
	// count as reads.
	SkipTouch bool
}

type Hit struct {
	BlockID  string  `json:"block_id"`
	RecordID string  `json:"record_id"`
	Type     string  `json:"type"`
	Slug     string  `json:"slug"`
	Heading  string  `json:"heading,omitempty"`
	Text     string  `json:"text"`
	Project  string  `json:"project,omitempty"`
	Status   string  `json:"status"`
	Score    float64 `json:"score"`
	Channel  string  `json:"channel"`
	Rank     int     `json:"-"`
	Updated  int64   `json:"-"`
	Occurred int64   `json:"-"`
	Anchor   string  `json:"anchor"`
	Title    string  `json:"-"`
	Subject  string  `json:"-"`
}

type RecallResult struct {
	Hits            []Hit    `json:"hits"`
	Context         string   `json:"context,omitempty"`
	Outside         int      `json:"outside"`
	OutsideCapped   bool     `json:"outside_capped,omitempty"`
	OutsideProjects []string `json:"outside_projects,omitempty"`
	Total           int      `json:"total"`
}

const (
	rrfK      = 60.0
	wSubject  = 1.0
	wLex      = 0.9
	wVec      = 0.8
	wItem     = 0.9
	priorProj = 0.15
	priorNew  = 0.05
	priorDone = -0.15
	// wVecOnly is the vector weight for a block with no lexical or subject
	// overlap. A pure-semantic hit is useful but must not outrank exact words.
	wVecOnly = 0.55
)

type candidate struct {
	rowid int64
	score float64
	vec   float64 // vector contribution, so a pure-vec hit can be discounted
	ch    uint8   // bitmask of the channels that found it, so the label can tell the truth
}

const (
	chSubject uint8 = 1 << iota
	chLex
	chVec
)

func channelName(m uint8) string {
	var parts []string
	if m&chSubject != 0 {
		parts = append(parts, "subject")
	}
	if m&chLex != 0 {
		parts = append(parts, "lex")
	}
	if m&chVec != 0 {
		parts = append(parts, "vec")
	}
	return strings.Join(parts, "+")
}

// filter renders the recall filters as SQL on a record alias. Pushing them
// into the candidate queries matters once the base grows: before, the channels
// took a global top-60 and only then dropped other projects and dead records,
// so a narrow project filter could lose every match it had.
// withProject=false is used by the outside summary, which counts exactly the
// records the project filter cut.
func (q RecallQuery) filter(alias string, withProject bool) (string, []any) {
	var cond []string
	var args []any
	add := func(expr string, v any) {
		cond = append(cond, expr)
		args = append(args, v)
	}
	if withProject && q.Project != "" {
		add(alias+".project = ?", q.Project)
	}
	if q.Type != "" {
		add(alias+".type = ?", q.Type)
	}
	if q.Status != "" {
		add(alias+".status = ?", q.Status)
	} else {
		cond = append(cond, alias+".status != 'dead'")
	}
	if q.Since > 0 {
		add("coalesce("+alias+".occurred_at, "+alias+".created_at) >= ?", q.Since)
	}
	if q.Until > 0 {
		add("coalesce("+alias+".occurred_at, "+alias+".created_at) <= ?", q.Until)
	}
	if len(cond) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(cond, " AND "), args
}

// Recall is one pipeline, not three features: candidates from subject, FTS and
// (later) vectors, fused by RRF, then priors, collapse and a character budget.
func (s *Store) Recall(q RecallQuery) (*RecallResult, error) {
	query := strings.TrimSpace(q.Query)
	if query == "" {
		return nil, invalid("query is required")
	}
	if q.K < 1 || q.K > 50 {
		q.K = 8
	}
	if q.Budget < 100 || q.Budget > 8000 {
		q.Budget = 1200
	}
	if q.Type != "" && q.Type != "fact" && q.Type != "thread" && q.Type != "project" && q.Type != "list" {
		return nil, invalid("type must be fact, thread, project or list")
	}
	if q.Status != "" {
		if _, err := validStatus(q.Status); err != nil {
			return nil, err
		}
	}
	norm := text.Normalize(query)
	filters := map[string]any{}
	if q.Project != "" {
		filters["project"] = q.Project
	}
	if q.Type != "" {
		filters["type"] = q.Type
	}
	if q.Status != "" {
		filters["status"] = q.Status
	}

	cands := map[int64]*candidate{}
	add := func(rowid int64, score float64, ch uint8) {
		c, ok := cands[rowid]
		if !ok {
			c = &candidate{rowid: rowid}
			cands[rowid] = c
		}
		c.score += score
		c.ch |= ch
		if ch == chVec {
			c.vec += score
		}
	}

	subjectGroups, err := s.subjectCandidates(norm, q)
	if err != nil {
		return nil, err
	}
	// One rank per record, not per block: a 40-block thread used to occupy
	// ranks 0..39 in this channel and push every other record behind it.
	for i, group := range subjectGroups {
		for _, rowid := range group {
			add(rowid, wSubject/(rrfK+float64(i)), chSubject)
		}
	}

	if s.embedder != nil {
		if qv, err := s.queryVector(context.Background(), query); err == nil && len(qv) > 0 {
			vecRows, err := s.vectorCandidates(qv, s.vecLimit(), q)
			if err == nil {
				for i, rowid := range vecRows {
					add(rowid, wVec/(rrfK+float64(i)), chVec)
				}
			}
		} else if err != nil {
			s.embedError(err)
		}
	}

	// Lexical recall runs twice: all content words (precise) and any of them
	// (broad). Precise hits outrank broad ones, but a broad hit is never lost
	// just because one word of the query lives in another block.
	if andExpr := text.MatchQuery(query); andExpr != "" {
		andRows, err := s.lexCandidates(andExpr, q)
		if err != nil {
			return nil, err
		}
		seen := map[int64]struct{}{}
		for i, rowid := range andRows {
			add(rowid, wLex/(rrfK+float64(i)), chLex)
			seen[rowid] = struct{}{}
		}
		// The broad pass exists to rescue partial matches (one query word in
		// another block). If the precise pass already filled the table, a
		// second full FTS scan only adds latency and noise.
		if orExpr := text.MatchQueryAny(query); len(andRows) < 3 && orExpr != "" && orExpr != andExpr {
			orRows, err := s.lexCandidates(orExpr, q)
			if err != nil {
				return nil, err
			}
			j := 0
			for _, rowid := range orRows {
				if _, ok := seen[rowid]; ok {
					continue
				}
				add(rowid, 0.5*wLex/(rrfK+float64(j)), chLex)
				j++
			}
		}
	}

	// List items sit outside block: their own FTS rows, lexical only. A film
	// in l.1 must answer "Dune" even though the list has no blocks.
	var itemHits []Hit
	if q.Type == "" || q.Type == "list" {
		if expr := text.MatchQuery(query); expr != "" {
			itemHits, err = s.itemCandidates(expr, q, 12)
			if err != nil {
				return nil, err
			}
			if len(itemHits) == 0 {
				if orExpr := text.MatchQueryAny(query); orExpr != "" && orExpr != expr {
					itemHits, err = s.itemCandidates(orExpr, q, 12)
					if err != nil {
						return nil, err
					}
				}
			}
		}
	}

	if len(cands) == 0 && len(itemHits) == 0 {
		// Filters now run in SQL, so "nothing found" can mean "the project
		// filter cut it". Ask the outside summary before answering, otherwise
		// the agent concludes the fact does not exist at all.
		outside, err := s.outsideSummary(q)
		if err != nil {
			return nil, err
		}
		inbox := s.captureHits(query, q, 3)
		if len(inbox) > 0 {
			res := &RecallResult{Context: q.Project, Hits: inbox, Total: len(inbox),
				Outside: outside.n, OutsideCapped: outside.capped, OutsideProjects: outside.projects}
			s.logRecall(q, res)
			return res, nil
		}
		s.logMiss(q, filters, 0)
		return &RecallResult{Context: q.Project, Outside: outside.n,
			OutsideCapped: outside.capped, OutsideProjects: outside.projects}, nil
	}

	rowids := make([]int64, 0, len(cands))
	for id := range cands {
		rowids = append(rowids, id)
	}
	blocks, err := s.loadHits(rowids)
	if err != nil {
		return nil, err
	}

	now := s.nowInt()
	ctxProject := q.Project
	if ctxProject == "" {
		ctxProject = q.DefaultProject
	}

	var all []Hit
	for rowid, c := range cands {
		b, ok := blocks[rowid]
		if !ok {
			continue
		}
		// Normalize by a fixed "perfect hit in both channels" instead of the
		// observed maximum: a weak result must look weak, not like 1.00.
		raw := c.score
		if c.ch == chVec {
			raw = c.vec / wVec * wVecOnly
		}
		score := raw / ((wSubject + wLex + wVec) / rrfK)
		if ctxProject != "" && b.Project == ctxProject {
			score += priorProj
		}
		if now-b.Updated < 30*86400 {
			score += priorNew
		}
		if b.Status == "done" && q.Status == "" {
			score += priorDone
		}
		if score > 1 {
			score = 1
		}
		h := b
		h.Score = score
		h.Channel = channelName(c.ch)
		all = append(all, h)
	}
	for i, h := range itemHits {
		score := (wItem / (rrfK + float64(i))) / ((wSubject + wLex + wVec) / rrfK)
		if ctxProject != "" && h.Project == ctxProject {
			score += priorProj
		}
		if now-h.Updated < 30*86400 {
			score += priorNew
		}
		if score > 1 {
			score = 1
		}
		h.Score = score
		h.Channel = "item"
		all = append(all, h)
	}

	// Block candidates were already filtered in SQL. This pass still guards
	// item hits (their query is separate) and any channel added later.
	context := ctxProject
	var kept []Hit
	for _, h := range all {
		if q.Project != "" && h.Project != q.Project {
			continue
		}
		if q.Type != "" && h.Type != q.Type {
			continue
		}
		if q.Status != "" && h.Status != q.Status {
			continue
		}
		if q.Status == "" && h.Status == "dead" {
			continue
		}
		if q.Since > 0 && h.Occurred < q.Since {
			continue
		}
		if q.Until > 0 && h.Occurred > q.Until {
			continue
		}
		kept = append(kept, h)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].Score != kept[j].Score {
			return kept[i].Score > kept[j].Score
		}
		if kept[i].Rank != kept[j].Rank {
			return kept[i].Rank > kept[j].Rank
		}
		return kept[i].Updated > kept[j].Updated
	})

	// Collapse: one record contributes at most two blocks, and near-identical
	// texts are one result. Without this the budget is spent on paraphrases.
	perRecord := map[string]int{}
	var collapsed []Hit
	for _, h := range kept {
		if perRecord[h.RecordID] >= 2 {
			continue
		}
		dup := false
		for _, prev := range collapsed {
			if text.Similar(prev.Text, h.Text) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		perRecord[h.RecordID]++
		collapsed = append(collapsed, h)
	}

	limit := q.Budget * 3 // ~3 characters per token for ru/en mono text
	used := 0
	res := &RecallResult{Context: context}
	for _, h := range collapsed {
		if len(res.Hits) >= q.K {
			break
		}
		line := formatHit(h)
		n := len([]rune(line)) + 1
		if used+n > limit && len(res.Hits) > 0 {
			break
		}
		used += n
		res.Hits = append(res.Hits, h)
	}
	if q.Type == "" {
		for _, h := range s.captureHits(query, q, 3) {
			if len(res.Hits) >= q.K {
				break
			}
			line := formatHit(h)
			n := len([]rune(line)) + 1
			if used+n > limit && len(res.Hits) > 0 {
				break
			}
			used += n
			res.Hits = append(res.Hits, h)
		}
	}
	res.Total = len(collapsed)
	// The outside summary is a full FTS scan without a limit. Only pay for it
	// when the filter actually truncated the answer: with a full page of
	// in-project hits the agent has no use for "there is more elsewhere".
	if q.Project != "" && len(res.Hits) < q.K {
		outside, err := s.outsideSummary(q)
		if err != nil {
			return nil, err
		}
		res.Outside = outside.n
		res.OutsideCapped = outside.capped
		res.OutsideProjects = outside.projects
	}

	if len(res.Hits) == 0 {
		s.logMiss(q, filters, 0)
	} else if !q.SkipTouch {
		s.touch(res.Hits)
	}
	s.logRecall(q, res)
	return res, nil
}

// logRecall is the client-day metric from the design: calls, not sessions.
func (s *Store) logRecall(q RecallQuery, res *RecallResult) {
	if q.ClientID == "" || q.ClientID == "eval" {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"hits": len(res.Hits), "project": q.Project, "filtered": q.Project != "",
	})
	_, _ = s.db.Exec(`INSERT INTO event(at, kind, client_id, payload) VALUES(?,?,?,?)`,
		s.nowInt(), "recall", q.ClientID, string(payload))
}

// embedError records at most a few failures per hour: an expired key must be
// visible, not a spin-loop of identical rows.
func (s *Store) embedError(err error) {
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM event WHERE kind = 'embed.error' AND at > ?`, s.nowInt()-3600).Scan(&n)
	if n >= 5 {
		return
	}
	payload, _ := json.Marshal(map[string]string{"error": err.Error()})
	_, _ = s.db.Exec(`INSERT INTO event(at, kind, client_id, payload) VALUES(?,?,?,?)`,
		s.nowInt(), "embed.error", "system", string(payload))
}

func (s *Store) subjectCandidates(norm string, q RecallQuery) ([][]int64, error) {
	if norm == "" {
		return nil, nil
	}
	var ids []string
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}

	cond, cargs := q.filter("r", true)
	phrases := text.Phrases(norm)
	if len(phrases) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(phrases)), ",")
		args := make([]any, 0, len(phrases)+len(cargs))
		for _, p := range phrases {
			args = append(args, p)
		}
		args = append(args, cargs...)
		rows, err := s.db.Query(`SELECT r.id, r.subject FROM record r
			WHERE r.subject IN (`+ph+`)`+cond+`
			ORDER BY r.rank DESC, r.updated_at DESC LIMIT 30`, args...)
		if err != nil {
			return nil, err
		}
		type subjectHit struct {
			id    string
			words int
		}
		var subs []subjectHit
		for rows.Next() {
			var sh subjectHit
			var subject string
			if err := rows.Scan(&sh.id, &subject); err != nil {
				rows.Close()
				return nil, err
			}
			sh.words = len(strings.Fields(subject))
			subs = append(subs, sh)
		}
		rows.Close()
		// A subject matching three query words is a better anchor than one
		// matching a single word; rank, then recency, break ties.
		sort.SliceStable(subs, func(i, j int) bool { return subs[i].words > subs[j].words })
		for _, sh := range subs {
			add(sh.id)
		}
	}

	if len([]rune(norm)) >= 3 {
		trigrams, err := s.anchorCandidates(norm, q)
		if err != nil {
			return nil, err
		}
		for _, id := range trigrams {
			add(id)
		}
	}
	return s.blocksByRecord(ids, q, 2)
}

func (s *Store) anchorCandidates(norm string, q RecallQuery) ([]string, error) {
	cond, cargs := q.filter("r", true)
	args := append([]any{text.Phrase(norm)}, cargs...)
	rows, err := s.db.Query(`SELECT r.id FROM anchor_fts
		JOIN record r ON r.rowid = anchor_fts.rowid
		WHERE anchor_fts MATCH ?`+cond+`
		ORDER BY anchor_fts.rank LIMIT 30`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// blocksByRecord returns at most perRecord blocks per record, in the order the
// records were ranked. The result is grouped so the caller can assign one
// channel rank per record instead of one per block.
func (s *Store) blocksByRecord(ids []string, q RecallQuery, perRecord int) ([][]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	cond, cargs := q.filter("r", true)
	args = append(args, cargs...)
	rows, err := s.db.Query(`SELECT b.rowid, b.record_id FROM block b
		JOIN record r ON r.id = b.record_id
		WHERE b.record_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`+cond+`
		ORDER BY b.record_id, b.ord`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[string][]int64{}
	for rows.Next() {
		var rowid int64
		var recID string
		if err := rows.Scan(&rowid, &recID); err != nil {
			return nil, err
		}
		if len(byID[recID]) < perRecord {
			byID[recID] = append(byID[recID], rowid)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([][]int64, 0, len(ids))
	for _, id := range ids {
		if group := byID[id]; len(group) > 0 {
			out = append(out, group)
		}
	}
	return out, nil
}

// outsideCap bounds the advisory count. The summary used to scan every match
// without a limit: on 50k blocks a common word cost 45 ms alone, which is most
// of the 100 ms budget spent on a number nobody acts on. "100+" is enough for
// the agent to know the record exists elsewhere.
const outsideCap = 100

type outsideResult struct {
	n        int
	capped   bool
	projects []string
}

// outsideSummary answers "what did the project filter cut": records that match
// the query under every other filter but live elsewhere. Each part is its own
// un-ordered query with a LIMIT, so a common word stops after one page instead
// of materializing the whole UNION; duplicates are dropped in Go. It runs only
// when the filter truncated the answer.
func (s *Store) outsideSummary(q RecallQuery) (outsideResult, error) {
	var res outsideResult
	if q.Project == "" {
		return res, nil
	}
	cond, cargs := q.filter("r", false)
	lim := outsideCap + 1
	seen := map[string]string{}

	run := func(sql string, args []any) error {
		rows, err := s.db.Query(sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, project string
			if err := rows.Scan(&id, &project); err != nil {
				return err
			}
			if _, ok := seen[id]; ok {
				continue
			}
			if len(seen) < outsideCap {
				seen[id] = project
			} else {
				res.capped = true
			}
		}
		return rows.Err()
	}

	expr := text.MatchQuery(q.Query)
	if expr == "" {
		expr = text.MatchQueryAny(q.Query)
	}
	if expr != "" {
		// The LIMIT must sit inside the FTS subquery: with a join and a project
		// filter the planner otherwise walks records instead of matches.
		args := append([]any{expr, lim, q.Project}, cargs...)
		if err := run(`SELECT b.record_id, coalesce(r.project,'')
			FROM (SELECT rowid FROM block_fts WHERE block_fts MATCH ? LIMIT ?) f
			JOIN block b ON b.rowid = f.rowid
			JOIN record r ON r.id = b.record_id
			WHERE r.project != ?`+cond, args); err != nil {
			return res, err
		}
	}
	if phrases := text.Phrases(q.Query); len(phrases) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(phrases)), ",")
		args := make([]any, 0, len(phrases)+2+len(cargs))
		for _, p := range phrases {
			args = append(args, p)
		}
		args = append(args, q.Project)
		args = append(args, cargs...)
		args = append(args, lim)
		if err := run(`SELECT r.id, coalesce(r.project,'')
			FROM record r
			WHERE r.subject IN (`+ph+`) AND r.project != ?`+cond+`
			LIMIT ?`, args); err != nil {
			return res, err
		}
	}
	if expr != "" && (q.Type == "" || q.Type == "list") {
		args := append([]any{expr, lim, q.Project}, cargs...)
		if err := run(`SELECT i.list_id, coalesce(r.project,'')
			FROM (SELECT rowid FROM item_fts WHERE item_fts MATCH ? LIMIT ?) f
			JOIN list_item i ON i.rowid = f.rowid
			JOIN record r ON r.id = i.list_id
			WHERE i.state != 'dropped' AND r.project != ?`+cond, args); err != nil {
			return res, err
		}
	}

	res.n = len(seen)
	projects := make([]string, 0, len(seen))
	for _, p := range seen {
		projects = append(projects, p)
	}
	res.projects = SortedProjects(projects)
	return res, nil
}

func (s *Store) lexCandidates(expr string, q RecallQuery) ([]int64, error) {
	cond, cargs := q.filter("r", true)
	args := append([]any{expr}, cargs...)
	rows, err := s.db.Query(`SELECT block_fts.rowid FROM block_fts
		JOIN block b ON b.rowid = block_fts.rowid
		JOIN record r ON r.id = b.record_id
		WHERE block_fts MATCH ?`+cond+` ORDER BY bm25(block_fts) LIMIT 60`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var rowid int64
		if err := rows.Scan(&rowid); err != nil {
			return nil, err
		}
		out = append(out, rowid)
	}
	return out, rows.Err()
}

// itemCandidates searches list items. They are not blocks: no vectors, no
// project duplication, just the item's own text joined to its list.
func (s *Store) itemCandidates(expr string, q RecallQuery, limit int) ([]Hit, error) {
	cond, cargs := q.filter("r", true)
	args := append([]any{expr}, cargs...)
	args = append(args, limit)
	rows, err := s.db.Query(`SELECT i.id, i.list_id, i.title, coalesce(i.note,''), r.slug, r.title,
		coalesce(r.project,''), r.status, r.updated_at, coalesce(r.occurred_at, r.created_at), r.rank
		FROM item_fts f
		JOIN list_item i ON i.rowid = f.rowid
		JOIN record r ON r.id = i.list_id
		WHERE item_fts MATCH ? AND i.state != 'dropped'`+cond+`
		ORDER BY f.rank LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Hit
	for rows.Next() {
		var h Hit
		var id, listID, title, note, slug, listTitle, project, status string
		var updated, occurred int64
		var rank int
		if err := rows.Scan(&id, &listID, &title, &note, &slug, &listTitle,
			&project, &status, &updated, &occurred, &rank); err != nil {
			return nil, err
		}
		h = Hit{
			BlockID: id, RecordID: listID, Type: "list", Slug: slug, Title: listTitle,
			Project: project, Status: status, Updated: updated, Occurred: occurred,
			Rank: rank, Anchor: slug, Heading: title,
		}
		h.Text = title
		if note != "" {
			h.Text += " — " + note
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Store) loadHits(rowids []int64) (map[int64]Hit, error) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(rowids)), ",")
	args := make([]any, len(rowids))
	for i, id := range rowids {
		args[i] = id
	}
	rows, err := s.db.Query(`SELECT b.rowid, b.id, b.record_id, b.ord, coalesce(b.heading,''), b.text, b.kind,
		r.type, r.slug, r.title, coalesce(r.subject,''), coalesce(r.project,''), r.status, r.updated_at,
		coalesce(r.occurred_at, r.created_at), r.rank
		FROM block b JOIN record r ON r.id = b.record_id WHERE b.rowid IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]Hit, len(rowids))
	for rows.Next() {
		var rowid int64
		var h Hit
		var ord int
		var kind string
		if err := rows.Scan(&rowid, &h.BlockID, &h.RecordID, &ord, &h.Heading, &h.Text, &kind,
			&h.Type, &h.Slug, &h.Title, &h.Subject, &h.Project, &h.Status, &h.Updated, &h.Occurred, &h.Rank); err != nil {
			return nil, err
		}
		h.Anchor = h.Slug
		if h.Heading != "" && h.Heading != h.Title {
			h.Anchor += "#" + h.Heading
		}
		if kind == "kv" {
			h.Text = h.Heading + ": " + h.Text
		}
		out[rowid] = h
	}
	return out, rows.Err()
}

// Hit carries no Title/Subject: the formatter wants slug and text, and the
// JSON form is for the CLI, not for the model.
func formatHit(h Hit) string {
	project := h.Project
	if project == "" {
		project = "~"
	}
	body := text.Clip(strings.ReplaceAll(h.Text, "\n", " "), 300)
	return fmt.Sprintf("%-8s %-24s %-16s %.2f [%s] %s",
		h.BlockID, text.Clip(h.Anchor, 24), project, h.Score, h.Channel, body)
}

// touch bumps access stats in one statement. One autocommit per hit meant one
// fsync per hit, which was most of the recall latency at 50k blocks.
func (s *Store) touch(hits []Hit) {
	if len(hits) == 0 {
		return
	}
	ids := make([]any, 0, len(hits)+1)
	seen := map[string]struct{}{}
	for _, h := range hits {
		if _, ok := seen[h.RecordID]; ok {
			continue
		}
		seen[h.RecordID] = struct{}{}
		ids = append(ids, h.RecordID)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := append([]any{s.nowInt()}, ids...)
	_, _ = s.db.Exec(`UPDATE record SET accessed_at = ?, accessed_count = accessed_count + 1 WHERE id IN (`+placeholders+`)`, args...)
}

func (s *Store) logMiss(q RecallQuery, filters map[string]any, count int) {
	f, _ := json.Marshal(filters)
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM recall_miss WHERE client_id = ? AND query = ? AND at > ?`,
		q.ClientID, q.Query, s.nowInt()-86400).Scan(&n)
	if n > 0 {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO recall_miss(at, client_id, query, filters, result_count) VALUES(?,?,?,?,?)`,
		s.nowInt(), q.ClientID, q.Query, string(f), count)
}

// Get returns the whole record. expand is accepted for forward compatibility;
// facts have a single block, so it changes nothing there.
func (s *Store) Get(idOrSlug string, expand bool) (*RecordView, error) {
	return s.GetRange(idOrSlug, expand, 0, 0)
}

// GetRange pages long threads: fromOrd is inclusive, limit 0 means "all".
func (s *Store) GetRange(idOrSlug string, expand bool, fromOrd, limit int) (*RecordView, error) {
	rec, err := s.GetRecord(idOrSlug)
	if err != nil {
		return nil, err
	}
	view := &RecordView{Record: rec, FromOrd: fromOrd}
	if err := s.db.QueryRow(`SELECT count(*) FROM block WHERE record_id = ?`, rec.ID).Scan(&view.BlocksTotal); err != nil {
		return nil, err
	}
	query := `SELECT id, record_id, ord, coalesce(heading,''), text, kind
		FROM block WHERE record_id = ? AND ord >= ? ORDER BY ord`
	args := []any{rec.ID, fromOrd}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b Block
		if err := rows.Scan(&b.ID, &b.RecordID, &b.Ord, &b.Heading, &b.Text, &b.Kind); err != nil {
			return nil, err
		}
		view.Blocks = append(view.Blocks, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if rec.Type == "project" {
		kv, err := s.projectKV(rec.ID)
		if err != nil {
			return nil, err
		}
		view.KV = kv
	}
	if rec.Type == "list" {
		items, err := s.ListItems(rec.ID)
		if err != nil {
			return nil, err
		}
		view.Items = items
	}
	links, err := s.Links(rec.ID)
	if err != nil {
		return nil, err
	}
	view.Links = links
	if rec.Type == "thread" && !expand && limit == 0 && len(view.Blocks) > 4 {
		// A thread can be long. Without expand show the newest blocks plus
		// every unanswered question, so the agent sees current state cheaply.
		var keep []Block
		for i, b := range view.Blocks {
			if b.Kind == "open" || i >= len(view.Blocks)-3 {
				keep = append(keep, b)
			}
		}
		view.Blocks = keep
	}
	return view, nil
}

type RecordView struct {
	Record
	Blocks      []Block    `json:"blocks,omitempty"`
	BlocksTotal int        `json:"blocks_total"`
	FromOrd     int        `json:"from_ord,omitempty"`
	KV          []KV       `json:"kv,omitempty"`
	Items       []ListItem `json:"items,omitempty"`
	Links       []Link     `json:"links,omitempty"`
}

type KV struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	Ord   int    `json:"ord"`
}

func (s *Store) ProjectKV(project string) ([]KV, error) {
	rec, err := s.findByKindAndName(s.db, "project", project)
	if err == ErrNotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.projectKV(rec.ID)
}

// projectKV reads the blocks that hold project memory: kind=kv is the only
// copy, so search, get and the resource cannot disagree.
func (s *Store) projectKV(recID string) ([]KV, error) {
	rows, err := s.db.Query(`SELECT coalesce(heading,''), text, ord FROM block
		WHERE record_id = ? AND kind = 'kv' ORDER BY ord, coalesce(heading,'')`, recID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KV
	for rows.Next() {
		var kv KV
		if err := rows.Scan(&kv.Key, &kv.Value, &kv.Ord); err != nil {
			return nil, err
		}
		out = append(out, kv)
	}
	return out, rows.Err()
}

// Index is the cheap map of the whole memory: projects, threads, lists and
// what is waiting in the inbox.
func (s *Store) Index() (string, error) {
	var b strings.Builder
	rows, err := s.db.Query(`SELECT title, slug, rev, (SELECT count(*) FROM block b WHERE b.record_id = record.id AND b.kind = 'kv')
		FROM record WHERE type = 'project' AND status != 'dead' ORDER BY title`)
	if err != nil {
		return "", err
	}
	b.WriteString("PROJECTS\n")
	for rows.Next() {
		var title, slug string
		var rev, keys int
		if err := rows.Scan(&title, &slug, &rev, &keys); err != nil {
			rows.Close()
			return "", err
		}
		fmt.Fprintf(&b, "  %-20s %d keys  rev %d\n", title, keys, rev)
	}
	rows.Close()

	rows, err = s.db.Query(`SELECT r.title, r.slug, count(b.id) FROM record r
		LEFT JOIN block b ON b.record_id = r.id
		WHERE r.type = 'thread' AND r.status != 'dead' GROUP BY r.id ORDER BY r.updated_at DESC`)
	if err != nil {
		return "", err
	}
	b.WriteString("THREADS\n")
	for rows.Next() {
		var title, slug string
		var blocks int
		if err := rows.Scan(&title, &slug, &blocks); err != nil {
			rows.Close()
			return "", err
		}
		fmt.Fprintf(&b, "  %-20s %d blocks  %s\n", title, blocks, slug)
	}
	rows.Close()

	rows, err = s.db.Query(`SELECT r.title, count(i.id) FROM record r
		LEFT JOIN list_item i ON i.list_id = r.id
		WHERE r.type = 'list' AND r.status != 'dead' GROUP BY r.id ORDER BY r.title`)
	if err != nil {
		return "", err
	}
	b.WriteString("LISTS\n")
	for rows.Next() {
		var title string
		var n int
		if err := rows.Scan(&title, &n); err != nil {
			rows.Close()
			return "", err
		}
		fmt.Fprintf(&b, "  %-20s %d items\n", title, n)
	}
	rows.Close()

	var facts, captures, misses int
	_ = s.db.QueryRow(`SELECT count(*) FROM record WHERE type = 'fact' AND status != 'dead'`).Scan(&facts)
	_ = s.db.QueryRow(`SELECT count(*) FROM capture WHERE distilled_at IS NULL`).Scan(&captures)
	_ = s.db.QueryRow(`SELECT count(*) FROM recall_miss WHERE at > ?`, s.nowInt()-7*86400).Scan(&misses)
	fmt.Fprintf(&b, "\nCOUNTS\n  facts %d · inbox %d · recall misses 7d %d\n", facts, captures, misses)
	return b.String(), nil
}

// ParseSince accepts a duration ("7d", "24h") or unix seconds. Anything else
// is a validation error: silently ignoring a filter is worse than refusing.
func ParseSince(s string, now time.Time) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return v, nil
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil {
			return 0, invalid("since must be unix seconds or a duration like 7d")
		}
		return now.Add(-time.Duration(n) * 24 * time.Hour).Unix(), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, invalid("since must be unix seconds or a duration like 7d")
	}
	return now.Add(-d).Unix(), nil
}

// Projects lists project names for resources/list.
func (s *Store) Projects() ([]string, error) {
	rows, err := s.db.Query(`SELECT title FROM record WHERE type = 'project' AND status != 'dead' ORDER BY title`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// captureHits surfaces undistilled dumps until the gardener exists. They are
// marked inbox and never outrank records: a raw thought is a signal, not an
// answer.
func (s *Store) captureHits(query string, q RecallQuery, limit int) []Hit {
	try := func(expr string) []Hit {
		if expr == "" {
			return nil
		}
		sql := `SELECT c.id, c.text, coalesce(c.project,''), c.at
			FROM capture_fts JOIN capture c ON c.rowid = capture_fts.rowid
			WHERE capture_fts MATCH ? AND c.distilled_at IS NULL`
		args := []any{expr}
		if q.Project != "" {
			sql += ` AND coalesce(c.project,'') = ?`
			args = append(args, q.Project)
		}
		if q.Since > 0 {
			sql += ` AND c.at >= ?`
			args = append(args, q.Since)
		}
		if q.Until > 0 {
			sql += ` AND c.at <= ?`
			args = append(args, q.Until)
		}
		sql += ` ORDER BY capture_fts.rank LIMIT ?`
		args = append(args, limit)
		rows, err := s.db.Query(sql, args...)
		if err != nil {
			return nil
		}
		defer rows.Close()
		var out []Hit
		for rows.Next() {
			var id, at int64
			var body, project string
			if err := rows.Scan(&id, &body, &project, &at); err != nil {
				return nil
			}
			out = append(out, Hit{
				BlockID: fmt.Sprintf("c.%d", id), Type: "capture", Text: body, Project: project,
				Status: "inbox", Channel: "inbox", Score: 0.3, Occurred: at, Anchor: "inbox",
			})
		}
		return out
	}
	if hits := try(text.MatchQuery(query)); len(hits) > 0 {
		return hits
	}
	return try(text.MatchQueryAny(query))
}

// ParseUntil accepts unix seconds or a YYYY-MM-DD date (end of that day, UTC).
func ParseUntil(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return v, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return 0, invalid("until must be unix seconds or YYYY-MM-DD")
	}
	return t.Add(24*time.Hour - time.Second).Unix(), nil
}

// vecLimit keeps the vector channel proportional to the corpus. A fixed 60
// meant 18% of a 338-block base and 0.12% of a 50k one; ten is enough for the
// eight-line answer, sixty is the ceiling.
func (s *Store) vecLimit() int {
	var n int
	if err := s.db.QueryRow(`SELECT coalesce(max(rowid),0) FROM block`).Scan(&n); err != nil {
		return 60
	}
	lim := n / 50
	if lim < 10 {
		lim = 10
	}
	if lim > 60 {
		lim = 60
	}
	return lim
}

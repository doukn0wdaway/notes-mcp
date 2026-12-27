package store

import (
	"context"
	"math"
	"sort"
	"time"
)

// Embedder is the query/document embedding surface. Nil means vectors are off,
// which is a valid permanent state: subject and FTS must work without them.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, int, error)
	Model() string
	Dim() int
}

type vecRow struct {
	rowid    int64
	recordID string
	v        []int8
	project  string
	typ      string
	status   string
	occurred int64
}

type qvec struct {
	v  []int8
	at time.Time
}

func (s *Store) SetEmbedder(e Embedder) {
	s.embedder = e
	s.qvec = map[string]qvec{}
	s.dropVectorCache()
	s.embedDown.Store(0)
}

const (
	embedTimeout  = 1500 * time.Millisecond
	embedCooldown = 5 * time.Minute
	// embedFormat is bumped when the text fed to the model changes. It is part
	// of the stored key, so old vectors are recomputed instead of being mixed
	// with vectors of a different shape.
	embedFormat = "@t2"
	// vecMinDot is the cosine floor (dot / 127^2). It is a guess until eval
	// says otherwise: unrelated texts often land at 0.15-0.3.
	vecMinDot = 20 * 127
)

func (s *Store) embedKey() string { return s.embedder.Model() + embedFormat }

func (s *Store) dropVectorCache() {
	s.vecMu.Lock()
	s.vecCache = nil
	s.vecMu.Unlock()
}

// EmbedPending writes vectors for blocks that have none or belong to an old
// model. It is the only writer, so no lock is needed beyond the DB.
func (s *Store) EmbedPending(ctx context.Context, batch int) (int, int, error) {
	if s.embedder == nil {
		return 0, 0, nil
	}
	if batch < 1 || batch > 128 {
		batch = 32
	}
	rows, err := s.db.Query(`SELECT b.rowid, b.id, coalesce(b.heading,''), b.text, b.kind,
		r.title, coalesce(r.subject,'')
		FROM block b JOIN record r ON r.id = b.record_id
		WHERE b.embed_vec IS NULL OR b.embed_model IS NULL OR b.embed_model != ?
		ORDER BY b.rowid LIMIT ?`, s.embedKey(), batch)
	if err != nil {
		return 0, 0, err
	}
	type pending struct {
		rowid int64
		id    string
		text  string
	}
	var items []pending
	for rows.Next() {
		var p pending
		var heading, body, kind, title, subject string
		if err := rows.Scan(&p.rowid, &p.id, &heading, &body, &kind, &title, &subject); err != nil {
			rows.Close()
			return 0, 0, err
		}
		p.text = embedText(title, subject, heading, body, kind)
		items = append(items, p)
	}
	rows.Close()
	if len(items) == 0 {
		return 0, 0, nil
	}
	texts := make([]string, len(items))
	for i, it := range items {
		texts[i] = it.text
	}
	vecs, tokens, err := s.embedder.Embed(ctx, texts)
	if err != nil {
		return 0, 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	for i, it := range items {
		if len(vecs[i]) == 0 {
			continue
		}
		q := quantize(vecs[i])
		if _, err := tx.Exec(`UPDATE block SET embed_model = ?, embed_dim = ?, embed_vec = ? WHERE rowid = ?`,
			s.embedKey(), len(vecs[i]), q, it.rowid); err != nil {
			return 0, 0, err
		}
	}
	if err := s.event(tx, "embed.usage", "system", map[string]any{
		"model": s.embedder.Model(), "blocks": len(items), "tokens": tokens,
	}); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	s.dropVectorCache()
	return len(items), tokens, nil
}

func matchVecFilter(v vecRow, q RecallQuery) bool {
	if q.Project != "" && v.project != q.Project {
		return false
	}
	if q.Type != "" && v.typ != q.Type {
		return false
	}
	if q.Status != "" && v.status != q.Status {
		return false
	}
	if q.Status == "" && v.status == "dead" {
		return false
	}
	if q.Since > 0 && v.occurred < q.Since {
		return false
	}
	if q.Until > 0 && v.occurred > q.Until {
		return false
	}
	return true
}

// quantize normalizes to unit length, then stores int8. The scale cancels in a
// dot product, so cosine similarity is just dot(q, v) / (127*127).
func quantize(v []float32) []byte {
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	norm = math.Sqrt(norm)
	out := make([]byte, len(v))
	if norm == 0 {
		return out
	}
	for i, x := range v {
		q := int8(math.Round(float64(x) / norm * 127))
		out[i] = byte(q)
	}
	return out
}

func dotInt8(a, b []int8) int {
	if len(a) != len(b) {
		return 0
	}
	sum := 0
	for i := range a {
		sum += int(a[i]) * int(b[i])
	}
	return sum
}

func bytesToInt8(b []byte) []int8 {
	out := make([]int8, len(b))
	for i, x := range b {
		out[i] = int8(x)
	}
	return out
}

// embedText is what the model sees. The block heading alone is often too
// short to carry meaning ("set 2.4, it worked"), so the record title
// leads, then the block heading, then the body. kv stays key: value.
func embedText(title, subject, heading, body, kind string) string {
	if kind == "kv" {
		return heading + ": " + body
	}
	head := heading
	if title != "" && title != heading {
		head = title + " · " + heading
	}
	if head == "" {
		head = subject
	}
	if head == "" {
		return body
	}
	return head + "\n" + body
}

func (s *Store) queryVector(ctx context.Context, query string) ([]int8, error) {
	s.mu.Lock()
	if s.qvec == nil {
		s.qvec = map[string]qvec{}
	}
	if c, ok := s.qvec[query]; ok && time.Since(c.at) < time.Hour {
		s.mu.Unlock()
		return c.v, nil
	}
	if len(s.qvec) > 256 {
		s.qvec = map[string]qvec{}
	}
	s.mu.Unlock()

	// Cooling down after a provider error: recall runs on subject + FTS, but a
	// vector already cached above is still valid.
	if until := s.embedDown.Load(); until > time.Now().Unix() {
		return nil, nil
	}

	cctx, cancel := context.WithTimeout(ctx, embedTimeout)
	defer cancel()
	vecs, _, err := s.embedder.Embed(cctx, []string{query})
	if err != nil {
		s.embedDown.Store(time.Now().Add(embedCooldown).Unix())
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, nil
	}
	q := bytesToInt8(quantize(vecs[0]))
	s.mu.Lock()
	s.qvec[query] = qvec{v: q, at: time.Now()}
	s.mu.Unlock()
	return q, nil
}

func (s *Store) loadVectors() ([]vecRow, error) {
	s.vecMu.Lock()
	if s.vecCache != nil {
		c := s.vecCache
		s.vecMu.Unlock()
		return c, nil
	}
	s.vecMu.Unlock()

	rows, err := s.db.Query(`SELECT b.rowid, b.record_id, b.embed_vec, coalesce(r.project,''), r.type, r.status,
		coalesce(r.occurred_at, r.created_at)
		FROM block b JOIN record r ON r.id = b.record_id
		WHERE b.embed_vec IS NOT NULL AND b.embed_model = ?`, s.embedKey())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []vecRow
	for rows.Next() {
		var v vecRow
		var raw []byte
		if err := rows.Scan(&v.rowid, &v.recordID, &raw, &v.project, &v.typ, &v.status, &v.occurred); err != nil {
			return nil, err
		}
		v.v = bytesToInt8(raw)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.vecMu.Lock()
	s.vecCache = out
	s.vecMu.Unlock()
	return out, nil
}

// vectorCandidates filters on record metadata before taking the top: metadata
// lives next to the vector, so a dead record or another project never occupies
// one of the 60 slots.
func (s *Store) vectorCandidates(q []int8, limit int, rq RecallQuery) ([]int64, error) {
	vecs, err := s.loadVectors()
	if err != nil {
		return nil, err
	}
	type scored struct {
		rowid    int64
		recordID string
		score    int
	}
	all := make([]scored, 0, len(vecs))
	for _, v := range vecs {
		if !matchVecFilter(v, rq) {
			continue
		}
		d := dotInt8(q, v.v)
		if d > vecMinDot { // ~0.16 cosine; below that it is noise, not a hit
			all = append(all, scored{rowid: v.rowid, recordID: v.recordID, score: d})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
	// One block per record: a 40-block thread would otherwise take every vec
	// slot and leave no room for other records. The rest of the record still
	// comes from lex when it matches.
	seen := map[string]struct{}{}
	out := make([]int64, 0, limit)
	for _, sc := range all {
		if _, ok := seen[sc.recordID]; ok {
			continue
		}
		seen[sc.recordID] = struct{}{}
		out = append(out, sc.rowid)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

package store

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

var evalTiers = map[string]bool{"entity": true, "lexical": true, "semantic": true}

// Eval is the P2 contract: recall@5 on our own queries, per tier. Without it
// "vectors helped" is an opinion.
func (s *Store) Eval(action, query, tier, expected string) (string, error) {
	switch action {
	case "add":
		query = strings.TrimSpace(query)
		if query == "" {
			return "", invalid("query is required")
		}
		if tier == "" {
			tier = "lexical"
		}
		if !evalTiers[tier] {
			return "", invalid("tier must be entity, lexical or semantic")
		}
		ids := strings.Fields(strings.ReplaceAll(expected, ",", " "))
		if len(ids) == 0 {
			return "", invalid("expected ids are required (comma separated)")
		}
		// Validate ids exist so a typo does not become a permanent 0 score.
		for _, id := range ids {
			if _, err := s.GetRecord(id); err != nil {
				return "", invalid("expected id not found: %s", id)
			}
		}
		if _, err := s.db.Exec(`INSERT INTO eval_query(text, tier, expected_ids, created_at) VALUES(?,?,?,?)`,
			query, tier, strings.Join(ids, " "), s.nowInt()); err != nil {
			return "", err
		}
		return fmt.Sprintf("eval + %s [%s] %d ids", query, tier, len(ids)), nil

	case "run":
		return s.runEval()

	case "suggest":
		rows, err := s.db.Query(`SELECT query, filters, result_count FROM recall_miss
			WHERE at > ? AND query NOT IN (SELECT text FROM eval_query)
			ORDER BY at DESC LIMIT 10`, s.nowInt()-30*86400)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var b strings.Builder
		b.WriteString("eval candidates (recent misses, not labeled yet):\n")
		n := 0
		for rows.Next() {
			var q, f string
			var count int
			if err := rows.Scan(&q, &f, &count); err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "  %s\n", q)
			n++
		}
		if n == 0 {
			b.WriteString("  empty\n")
		}
		return b.String(), nil
	}
	return "", invalid("action must be add, run or suggest")
}

type evalRow struct {
	query    string
	tier     string
	expected []string
}

func (s *Store) runEval() (string, error) {
	rows, err := s.db.Query(`SELECT text, tier, expected_ids FROM eval_query ORDER BY id`)
	if err != nil {
		return "", err
	}
	var cases []evalRow
	for rows.Next() {
		var e evalRow
		var ids string
		if err := rows.Scan(&e.query, &e.tier, &ids); err != nil {
			rows.Close()
			return "", err
		}
		e.expected = strings.Fields(ids)
		cases = append(cases, e)
	}
	rows.Close()
	if len(cases) == 0 {
		return "eval is empty: run eval add <query> <tier> <id,id> first\n", nil
	}

	type stat struct{ hit, n int }
	byTier := map[string]*stat{}
	var b strings.Builder
	totalHit, totalN := 0, 0
	for _, c := range cases {
		res, err := s.Recall(RecallQuery{
			Query: c.query, K: 5, Budget: 1200, ClientID: "eval",
		})
		if err != nil {
			return "", err
		}
		want := map[string]bool{}
		for _, id := range c.expected {
			want[id] = true
		}
		hit := false
		for _, h := range res.Hits {
			if want[h.RecordID] || want[h.Slug] {
				hit = true
				break
			}
		}
		st := byTier[c.tier]
		if st == nil {
			st = &stat{}
			byTier[c.tier] = st
		}
		st.n++
		totalN++
		if hit {
			st.hit++
			totalHit++
		}
	}
	tiers := make([]string, 0, len(byTier))
	for t := range byTier {
		tiers = append(tiers, t)
	}
	sort.Strings(tiers)
	for _, t := range tiers {
		st := byTier[t]
		fmt.Fprintf(&b, "%-8s %d/%d  recall@5 %.2f\n", t, st.hit, st.n, float64(st.hit)/float64(st.n))
	}
	fmt.Fprintf(&b, "overall  %d/%d  recall@5 %.2f\n", totalHit, totalN, float64(totalHit)/float64(totalN))
	payload, _ := json.Marshal(map[string]any{"hit": totalHit, "n": totalN})
	if _, err := s.db.Exec(`INSERT INTO event(at, kind, client_id, payload) VALUES(?,?,?,?)`,
		s.nowInt(), "eval.run", "system", string(payload)); err != nil {
		return "", err
	}
	return b.String(), nil
}

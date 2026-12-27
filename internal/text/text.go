// Package text holds the normalization rules shared by the writer and recall.
// One place for "what a word is": if recall and the writer disagree here,
// search breaks in ways no eval can explain.
package text

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/blevesearch/snowballstem"
	"github.com/blevesearch/snowballstem/english"
	"github.com/blevesearch/snowballstem/russian"
)

// Normalize folds case, Cyrillic yo→ye and punctuation. It is the form stored
// in record.subject and in anchor_fts.
func Normalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	space := true
	for _, r := range s {
		if r == 'ё' {
			r = 'е'
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			space = false
			continue
		}
		if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// Tokens splits already normalized text.
func Tokens(norm string) []string {
	if norm == "" {
		return nil
	}
	return strings.Fields(norm)
}

func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

func hasLatin(s string) bool {
	for _, r := range s {
		if r >= 'a' && r <= 'z' {
			return true
		}
	}
	return false
}

// Stem applies snowball ru/en to one normalized token. Rule: russian stemmer
// for tokens with Cyrillic, english for latin-only tokens longer than 2 runes.
func Stem(tok string) string {
	if tok == "" || len(tok) < 3 {
		return tok
	}
	env := snowballstem.NewEnv(tok)
	switch {
	case hasCyrillic(tok):
		russian.Stem(env)
	case hasLatin(tok):
		english.Stem(env)
	default:
		return tok
	}
	out := env.Current()
	if out == "" {
		return tok
	}
	return out
}

// SearchText produces the FTS5 body: normalized, stemmed tokens. The
// display text lives in block.text; only this column is tokenized away.
func SearchText(parts ...string) string {
	var out []string
	for _, p := range parts {
		for _, tok := range Tokens(Normalize(p)) {
			out = append(out, Stem(tok))
		}
	}
	return strings.Join(out, " ")
}

// stopwords are filtered before FTS. Without them "where is the sops key"
// becomes an OR over "where", "the", "sops" and a query with no content still
// matches everything. Russian and English only: the two languages the memory
// holds.
var stopwords = func() map[string]struct{} {
	words := `и в во не на с со а но что как где когда это тот та то для по из от до у к ко о об
за же ли бы или если чем там тут вот уже еще ещё можно нужно надо был была было быть есть все всё
при про без над под между через только так его ее её их мы вы я ты он она оно они свой своя мой моя нет этого этот эта эти
the a an and or of to in on at for with from by is are was were be been it this that these those
i we you he she they my our what where when how do does did not no yes as if then than but so
can could should would`
	m := map[string]struct{}{}
	for _, w := range strings.Fields(words) {
		m[w] = struct{}{}
	}
	return m
}()

func queryTokens(q string) []string {
	toks := Tokens(Normalize(q))
	var out []string
	for _, t := range toks {
		if _, ok := stopwords[t]; ok {
			continue
		}
		out = append(out, t)
	}
	// A query made only of stopwords still has to search something: better a
	// noisy answer than pretending the query was empty.
	if len(out) == 0 {
		out = toks
	}
	if len(out) > 12 {
		out = out[:12]
	}
	return out
}

func ftsExpr(toks []string, op string) string {
	if len(toks) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(toks))
	for _, t := range toks {
		quoted = append(quoted, `"`+Stem(t)+`"`)
	}
	return strings.Join(quoted, " "+op+" ")
}

// MatchQuery is the precise form: all content words must appear. Recall falls
// back to MatchQueryAny when it finds nothing, so precision never costs recall.
func MatchQuery(q string) string { return ftsExpr(queryTokens(q), "AND") }

// MatchQueryAny is the fallback: any content word matches.
func MatchQueryAny(q string) string { return ftsExpr(queryTokens(q), "OR") }

// Phrases returns 1..3-word contiguous phrases of the content words, longest
// first. record.subject is stored normalized and is 1-3 words by contract, so
// exact IN over these phrases catches "zellij" inside "what about zellij",
// which the old whole-query comparison never did.
func Phrases(q string) []string {
	// Raw tokens, not queryTokens: a subject is stored as written, so a
	// stopword inside it ("key for sops") must stay part of the phrase.
	toks := Tokens(Normalize(q))
	if len(toks) == 0 {
		return nil
	}
	if len(toks) > 12 {
		toks = toks[:12]
	}
	out := make([]string, 0, len(toks)*3)
	seen := map[string]bool{}
	for n := 3; n >= 1; n-- {
		for i := 0; i+n <= len(toks); i++ {
			p := strings.Join(toks[i:i+n], " ")
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// Phrase wraps a normalized string for the trigram index. Trigram MATCH needs
// at least three runes; shorter queries have no anchor channel at all.
func Phrase(norm string) string {
	norm = strings.ReplaceAll(norm, `"`, `""`)
	return `"` + norm + `"`
}

// Trigrams returns the set of 3-rune shingles of normalized text.
func Trigrams(s string) map[string]struct{} {
	r := []rune(Normalize(s))
	out := make(map[string]struct{}, len(r))
	for i := 0; i+3 <= len(r); i++ {
		out[string(r[i:i+3])] = struct{}{}
	}
	return out
}

// Similar reports near-duplicates by trigram jaccard. Used before spending
// the recall budget on two paraphrases of one fact.
func Similar(a, b string) bool {
	x, y := Trigrams(a), Trigrams(b)
	if len(x) == 0 || len(y) == 0 {
		return false
	}
	inter := 0
	for g := range x {
		if _, ok := y[g]; ok {
			inter++
		}
	}
	union := len(x) + len(y) - inter
	return union > 0 && float64(inter)/float64(union) > 0.8
}

// Clip shortens by runes and marks the cut, so the agent knows it is reading
// a fragment and can call get.
func Clip(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	if n < 2 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`\b(nk|sk|pk|rk)_[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\b(ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`(?i)\b(password|passwd|secret|api[_-]?key|token)\s*[:=]\s*\S{8,}`),
	regexp.MustCompile(`\b[A-Za-z0-9+/]{40,}={0,2}\b`),
	regexp.MustCompile(`\b[0-9]{8,10}:[A-Za-z0-9_-]{30,}\b`), // bot token
}

// LooksSecret is a deny-list, not a scanner: it exists so an agent that pastes
// a key gets a rejection and the "store a pointer" hint instead of a leak.
func LooksSecret(s string) bool {
	for _, re := range secretPatterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

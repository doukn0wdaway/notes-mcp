package store

import (
	"fmt"
	"sort"
	"strings"
)

func plural(n int, one, few, many string) string {
	if n%10 == 1 && n%100 != 11 {
		return one
	}
	if n%10 >= 2 && n%10 <= 4 && (n%100 < 10 || n%100 >= 20) {
		return few
	}
	return many
}

// Text is the model-facing recall answer: header, one line per hit, and an
// explicit note about what the project filter cut.
func (r *RecallResult) Text() string {
	var b strings.Builder
	if len(r.Hits) == 0 {
		fmt.Fprintf(&b, "0 %s", plural(0, "match", "matches", "matches"))
		if r.Context != "" {
			fmt.Fprintf(&b, " (context: %s)", r.Context)
		}
		b.WriteString("\n")
		if r.Outside > 0 {
			// Zero inside the filter is not zero overall: say what was cut,
			// otherwise the agent concludes the fact does not exist.
			b.WriteString(r.outsideLine())
		} else {
			b.WriteString("Try a shorter query or remove project.\n")
		}
		return b.String()
	}
	fmt.Fprintf(&b, "%d %s", len(r.Hits), plural(len(r.Hits), "match", "matches", "matches"))
	if r.Context != "" {
		fmt.Fprintf(&b, " (context: %s)", r.Context)
	}
	b.WriteString("\n")
	for _, h := range r.Hits {
		b.WriteString(formatHit(h))
		b.WriteString("\n")
	}
	if r.Outside > 0 {
		b.WriteString(r.outsideLine())
	}
	return b.String()
}

func (r *RecallResult) outsideLine() string {
	var b strings.Builder
	names := strings.Join(r.OutsideProjects, ", ")
	mark := ""
	if r.OutsideCapped {
		mark = "+"
	}
	fmt.Fprintf(&b, "more: %d%s outside %s", r.Outside, mark, r.Context)
	if names != "" {
		fmt.Fprintf(&b, " (%s)", names)
	}
	b.WriteString(" — same recall without project\n")
	return b.String()
}

// RenderView is what get returns: the record, its blocks and, for a project,
// the kv rows in dictionary order.
func RenderView(v *RecordView) string {
	var b strings.Builder
	project := v.Project
	if project == "" {
		project = "~"
	}
	fmt.Fprintf(&b, "%s  %s  %s  rev %d  %s\n", v.ID, v.Slug, project, v.Rev, v.Status)
	if v.Subject != "" && v.Subject != v.Slug {
		fmt.Fprintf(&b, "subject: %s\n", v.Subject)
	}
	if v.BlocksTotal > len(v.Blocks) && len(v.Blocks) > 0 {
		fmt.Fprintf(&b, "blocks %d-%d of %d (from_ord=%d)\n",
			v.Blocks[0].Ord, v.Blocks[len(v.Blocks)-1].Ord, v.BlocksTotal, v.Blocks[0].Ord)
	}
	for _, kv := range v.KV {
		fmt.Fprintf(&b, "%s: %s\n", kv.Key, kv.Value)
	}
	for _, bl := range v.Blocks {
		if bl.Kind == "kv" {
			continue // already printed from kv, one fact one place
		}
		if bl.Heading != "" && bl.Heading != v.Title {
			fmt.Fprintf(&b, "\n## %s\n", bl.Heading)
		}
		b.WriteString(bl.Text)
		b.WriteString("\n")
	}
	for _, it := range v.Items {
		extra := ""
		if it.Rating > 0 {
			extra += fmt.Sprintf(" %d/10", it.Rating)
		}
		if it.Note != "" {
			extra += "  " + it.Note
		}
		fmt.Fprintf(&b, "  %s  %-8s %s%s\n", it.ID, it.State, it.Title, extra)
	}
	if len(v.Links) > 0 {
		b.WriteString("\nlinks:\n")
		for _, l := range v.Links {
			fmt.Fprintf(&b, "  %s -[%s]-> %s\n", l.Src, l.Kind, l.Dst)
		}
	}
	return b.String()
}

// SimilarText renders the advisory duplicate list without pretending it is a
// search result.
func SimilarText(hits []Hit) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("similar:\n")
	for _, h := range hits {
		fmt.Fprintf(&b, "  %s  %.2f  %s\n", h.BlockID, h.Score, strings.ReplaceAll(h.Text, "\n", " "))
	}
	return b.String()
}

func SortedProjects(names []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, n := range names {
		if n == "" {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

package store

import (
	"context"
	"strings"
	"testing"
)

type fakeEmbedder struct{ dim int }

func (f *fakeEmbedder) Model() string { return "fake-1" }
func (f *fakeEmbedder) Dim() int      { return f.dim }

// Two semantic buckets: terminal tools vs everything else. Enough to prove
// the vector channel works without a network.
func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, int, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, f.dim)
		v[1] = 0.2
		low := strings.ToLower(t)
		for _, w := range []string{"мультиплексор", "терминал", "панел", "консол", "zellij", "tmux"} {
			if strings.Contains(low, w) {
				v[0] = 1
				break
			}
		}
		out[i] = v
	}
	return out, 3 * len(texts), nil
}

func TestVectorChannel(t *testing.T) {
	st := newTestStore(t)
	st.SetEmbedder(&fakeEmbedder{dim: 16})
	res, err := st.RememberFact("zellij", "мультиплексор терминала", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EmbedPending(context.Background(), 32); err != nil {
		t.Fatal(err)
	}

	// No lexical overlap with the fact: only vectors can find it.
	got, err := st.Recall(RecallQuery{Query: "панели в консоли", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hits) == 0 || got.Hits[0].RecordID != res.Record.ID {
		t.Fatalf("vector recall: %+v", got.Hits)
	}
	if got.Hits[0].Channel != "vec" {
		t.Fatalf("channel = %q, want vec", got.Hits[0].Channel)
	}

	// The subject channel must still win for an exact name.
	named, err := st.Recall(RecallQuery{Query: "zellij", K: 5, Budget: 1200})
	if err != nil || len(named.Hits) == 0 || named.Hits[0].RecordID != res.Record.ID {
		t.Fatalf("subject recall broken: %v %+v", err, named)
	}
}

func TestEvalRecall(t *testing.T) {
	st := newTestStore(t)
	st.SetEmbedder(&fakeEmbedder{dim: 16})
	res, err := st.RememberFact("zellij", "мультиплексор терминала", "", 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EmbedPending(context.Background(), 32); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Eval("add", "панели в консоли", "semantic", res.Record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Eval("add", "zellij", "entity", res.Record.ID); err != nil {
		t.Fatal(err)
	}
	out, err := st.Eval("run", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"semantic", "entity", "overall", "recall@5 1.00"} {
		if !strings.Contains(out, want) {
			t.Fatalf("eval output lacks %q:\n%s", want, out)
		}
	}
}

func TestVectorCandidatesOnePerRecord(t *testing.T) {
	st := newTestStore(t)
	st.SetEmbedder(&fakeEmbedder{dim: 16})
	v := make([]int8, 16)
	v[0] = 127
	st.vecCache = []vecRow{
		{rowid: 1, recordID: "r.a", v: v},
		{rowid: 2, recordID: "r.a", v: v},
		{rowid: 3, recordID: "r.a", v: v},
		{rowid: 4, recordID: "r.b", v: v},
	}
	q := make([]int8, 16)
	q[0] = 127
	out, err := st.vectorCandidates(q, 2, RecallQuery{})
	if err != nil {
		t.Fatal(err)
	}
	// Three blocks of r.a must not take both slots: one record, one block.
	if len(out) != 2 {
		t.Fatalf("got %d candidates: %v", len(out), out)
	}
	rec := map[int64]string{1: "r.a", 2: "r.a", 3: "r.a", 4: "r.b"}
	if rec[out[0]] == rec[out[1]] {
		t.Fatalf("both slots from one record: %v", out)
	}
}

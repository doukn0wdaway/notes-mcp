package store

import (
	"strings"
	"testing"
)

func TestCaptureGardenQueue(t *testing.T) {
	st := newTestStore(t)
	id1, err := st.Dump("первый сырой дамп", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.Dump("второй сырой дамп", "nade-factory", "test")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := st.PendingCaptures(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].ID != id1 || pending[1].ID != id2 || pending[1].Project != "nade-factory" {
		t.Fatalf("pending = %+v", pending)
	}

	if err := st.CaptureFailed(id1, "bad json"); err != nil {
		t.Fatal(err)
	}
	pending, _ = st.PendingCaptures(10)
	if pending[0].Attempts != 1 || pending[0].Text == "" {
		t.Fatalf("attempt not counted: %+v", pending)
	}

	if err := st.MarkCaptureDistilled(id1, "gardener", map[string]any{"actions": []string{"fact f.1"}}); err != nil {
		t.Fatal(err)
	}
	// idempotent second call
	if err := st.MarkCaptureDistilled(id1, "gardener", map[string]any{"actions": []string{}}); err != nil {
		t.Fatal(err)
	}
	pending, _ = st.PendingCaptures(10)
	if len(pending) != 1 || pending[0].ID != id2 {
		t.Fatalf("distilled capture still pending: %+v", pending)
	}
	review, err := st.Review(10)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(review, "INBOX 1") || !strings.Contains(review, "GARDENER (7d)") {
		t.Fatalf("review = %s", review)
	}
	if err := st.RecordGardenRun(2, 1, 3, 1, 500, "test-model"); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGardenError("provider down"); err != nil {
		t.Fatal(err)
	}
	stats, err := st.GardenStats(7)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Inbox != 1 || stats.WithAttempts != 0 || stats.Runs != 1 || stats.Processed != 2 ||
		stats.Distilled != 1 || stats.Applied != 3 || stats.Failed != 1 || stats.Tokens != 500 {
		t.Fatalf("stats = %+v", stats)
	}
	if len(stats.Errors) != 2 || stats.Errors[1].Error != "provider down" {
		t.Fatalf("errors = %+v", stats.Errors)
	}
	text, err := st.GardenStatsText(7)
	if err != nil || !strings.Contains(text, "provider down") || !strings.Contains(text, "last run") {
		t.Fatalf("stats text = %q err=%v", text, err)
	}
	// Distilled capture no longer appears as [inbox] in recall.
	got, err := st.Recall(RecallQuery{Query: "первый сырой дамп", K: 5, Budget: 1200})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range got.Hits {
		if h.Type == "capture" && h.BlockID == "c.1" {
			t.Fatalf("distilled capture recalled: %+v", got.Hits)
		}
	}
}

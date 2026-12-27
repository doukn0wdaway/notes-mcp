package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyBackup(t *testing.T) {
	st := newTestStore(t)
	if _, err := st.RememberFact("zellij", "мультиплексор", "", 0, "test"); err != nil {
		t.Fatal(err)
	}
	path, err := st.Backup(t.TempDir(), 2)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Verify(path)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if rep.Integrity != "ok" || rep.Version != SchemaVersion || rep.Records != 1 || rep.Blocks == 0 {
		t.Fatalf("report: %+v", rep)
	}
}

func TestVerifyRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-db.db")
	if err := os.WriteFile(path, []byte("just some bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(path); err == nil {
		t.Fatal("garbage passed verification")
	}
}

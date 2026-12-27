package text

import "testing"

func TestNormalize(t *testing.T) {
	got := Normalize("  Ёжик, NixOS!  flake.nix ")
	if got != "ежик nixos flake nix" {
		t.Fatalf("normalize = %q", got)
	}
	if Normalize("") != "" {
		t.Fatal("empty input must stay empty")
	}
}

func TestStemMatchesInflections(t *testing.T) {
	pairs := [][2]string{
		{"мультиплексоры", "мультиплексор"},
		{"layouts", "layout"},
		{"заметки", "заметка"},
	}
	for _, p := range pairs {
		if Stem(p[0]) != Stem(p[1]) {
			t.Fatalf("stem(%q)=%q, stem(%q)=%q", p[0], Stem(p[0]), p[1], Stem(p[1]))
		}
	}
}

func TestMatchQuery(t *testing.T) {
	q := MatchQuery("где ключ sops")
	if q == "" {
		t.Fatal("empty match query")
	}
	for _, part := range []string{`"ключ"`, `"sop"`, " AND "} {
		if !contains(q, part) {
			t.Fatalf("%q missing from %q", part, q)
		}
	}
	if MatchQuery("!!!") != "" {
		t.Fatal("punctuation-only query must be empty")
	}
	if MatchQueryAny("где ключ sops") != `"ключ" OR "sop"` {
		t.Fatalf("fallback = %q", MatchQueryAny("где ключ sops"))
	}
}

func TestSimilar(t *testing.T) {
	if !Similar("мультиплексор терминала", "мультиплексор терминала!") {
		t.Fatal("near-identical texts must collapse")
	}
	if Similar("мультиплексор", "совсем другое") {
		t.Fatal("different texts must not collapse")
	}
}

func TestLooksSecret(t *testing.T) {
	secrets := []string{
		"ghp_0123456789abcdefghijklmnopqrstuv",
		"password=hunter2hunter2",
		"-----BEGIN OPENSSH PRIVATE KEY-----",
		"AKIAIOSFODNN7EXAMPLE",
	}
	for _, s := range secrets {
		if !LooksSecret(s) {
			t.Fatalf("not detected: %q", s)
		}
	}
	if LooksSecret("sops ops/secrets.enc.yaml") {
		t.Fatal("a pointer is not a secret")
	}
}

func TestClip(t *testing.T) {
	if Clip("abcdef", 4) != "abc…" {
		t.Fatalf("clip = %q", Clip("abcdef", 4))
	}
	if Clip("abc", 4) != "abc" {
		t.Fatal("short text must not change")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

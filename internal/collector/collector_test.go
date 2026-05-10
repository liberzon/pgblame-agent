package collector

import "testing"

func TestHashQuery_StableAcrossWhitespace(t *testing.T) {
	a := HashQuery("SELECT 1 FROM messages WHERE id = $1")
	b := HashQuery("  SELECT 1   FROM messages\nWHERE id = $1\t\n")
	if a != b {
		t.Fatalf("expected equal hashes across whitespace, got %x vs %x", a, b)
	}
}

func TestHashQuery_DifferentForDifferentQueries(t *testing.T) {
	a := HashQuery("SELECT 1 FROM messages WHERE id = $1")
	b := HashQuery("SELECT 2 FROM messages WHERE id = $1")
	if a == b {
		t.Fatalf("expected different hashes, both were %x", a)
	}
}

func TestHashQuery_Length(t *testing.T) {
	h := HashQuery("anything")
	if len(h) != 16 {
		t.Fatalf("expected 16-byte hash, got %d", len(h))
	}
}

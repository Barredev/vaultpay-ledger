package service

import "testing"

func TestHashRequest_DeterministicAndSensitiveToChanges(t *testing.T) {
	p1 := map[string]any{"b": 2, "a": 1}
	p2 := map[string]any{"a": 1, "b": 2}
	p3 := map[string]any{"a": 1, "b": 999}

	h1, err := HashRequest("TRANSFER", p1)
	if err != nil {
		t.Fatalf("HashRequest(p1): %v", err)
	}
	h2, err := HashRequest("TRANSFER", p2)
	if err != nil {
		t.Fatalf("HashRequest(p2): %v", err)
	}
	h3, err := HashRequest("TRANSFER", p3)
	if err != nil {
		t.Fatalf("HashRequest(p3): %v", err)
	}
	hDiffOp, err := HashRequest("TOPUP", p1)
	if err != nil {
		t.Fatalf("HashRequest(TOPUP): %v", err)
	}

	if h1 != h2 {
		t.Fatalf("expected deterministic hash regardless of map insertion order: %s != %s", h1, h2)
	}
	if h1 == h3 {
		t.Fatalf("expected different payload to produce different hash")
	}
	if h1 == hDiffOp {
		t.Fatalf("expected different operation to produce different hash")
	}
}

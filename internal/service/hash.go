package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// HashRequest computes a deterministic SHA-256 fingerprint of an operation and its canonical payload.
// Go's encoding/json marshals struct fields in declaration order and sorts map keys lexicographically,
// making the resulting digest deterministic for equivalent payloads.
func HashRequest(operation string, payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal payload for hash: %w", err)
	}
	sum := sha256.Sum256([]byte(operation + ":" + string(raw)))
	return hex.EncodeToString(sum[:]), nil
}

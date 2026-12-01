package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSortAccountIDsForLock_DeterministicRegardlessOfDirection(t *testing.T) {
	a := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	b := uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")

	first1, second1 := SortAccountIDsForLock(a, b)
	first2, second2 := SortAccountIDsForLock(b, a)

	if first1 != a || second1 != b {
		t.Fatalf("SortAccountIDsForLock(a,b) = (%s, %s), want (%s, %s)", first1, second1, a, b)
	}
	if first1 != first2 || second1 != second2 {
		t.Fatalf("SortAccountIDsForLock is not symmetric: (%s,%s) vs (%s,%s)", first1, second1, first2, second2)
	}
}

func TestIsBalancedEntries(t *testing.T) {
	tests := []struct {
		name    string
		entries []LedgerEntry
		want    bool
	}{
		{
			name:    "empty entries",
			entries: nil,
			want:    false,
		},
		{
			name: "single entry cannot be balanced",
			entries: []LedgerEntry{
				{Direction: EntryDirectionCredit, Amount: 1000, SignedAmount: 1000},
			},
			want: false,
		},
		{
			name: "valid double entry",
			entries: []LedgerEntry{
				{Direction: EntryDirectionDebit, Amount: 50000, SignedAmount: -50000},
				{Direction: EntryDirectionCredit, Amount: 50000, SignedAmount: 50000},
			},
			want: true,
		},
		{
			name: "unbalanced entries",
			entries: []LedgerEntry{
				{Direction: EntryDirectionDebit, Amount: 50000, SignedAmount: -50000},
				{Direction: EntryDirectionCredit, Amount: 40000, SignedAmount: 40000},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsBalancedEntries(tc.entries); got != tc.want {
				t.Errorf("IsBalancedEntries() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLedgerCursor_RoundTripAndValidation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	id := uuid.New()
	token := LedgerCursor{CreatedAt: now, ID: id}.Encode()

	decoded, err := DecodeLedgerCursor(token)
	if err != nil {
		t.Fatalf("DecodeLedgerCursor() unexpected error: %v", err)
	}
	if !decoded.CreatedAt.Equal(now) || decoded.ID != id {
		t.Fatalf("decoded = (%v, %s), want (%v, %s)", decoded.CreatedAt, decoded.ID, now, id)
	}

	if _, err := DecodeLedgerCursor("!!!not-valid-base64!!!"); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("malformed cursor err = %v, want %v", err, ErrInvalidCursor)
	}
}

package service

import (
	"encoding/base64"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/service/domainerr"

	"github.com/google/uuid"
)

func TestCursorScopeAndPrecision(t *testing.T) {
	userID := uuid.New()
	scope := OwnedCursorScope("orders", userID)
	p := repo.ListPosition{ID: uuid.New(), CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.FixedZone("UTC+8", 8*3600))}
	if pos, err := scope.Decode(""); err != nil || pos != nil {
		t.Fatal("expected first page")
	}
	token := scope.Encode(p)
	got, err := scope.Decode(token)
	if err != nil || got == nil || got.ID != p.ID || !got.CreatedAt.Equal(p.CreatedAt) || got.CreatedAt.Location() != time.UTC {
		t.Fatalf("cursor roundtrip: %+v %v", got, err)
	}
	for _, other := range []CursorScope{OwnedCursorScope("invoices", userID), OwnedCursorScope("orders", uuid.New()), NewCursorScope("\x00")} {
		if _, err := other.Decode(token); !domainerr.IsCode(err, domainerr.CodeInvalidArgument) {
			t.Fatalf("accepted unrelated scope: %v", err)
		}
	}
	for _, bad := range []string{"bad!", token + "\n", "YWJj",
		base64.RawURLEncoding.EncodeToString([]byte("v1|bad|bad|" + string(scope))),
		base64.RawURLEncoding.EncodeToString([]byte("v1|2026-01-01T00:00:00.000000Z|bad|" + string(scope))),
	} {
		if _, err := scope.Decode(bad); !domainerr.IsCode(err, domainerr.CodeInvalidArgument) {
			t.Errorf("malformed cursor: %v", err)
		}
	}
}

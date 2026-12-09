package bunstore

import (
	"testing"

	"backend/internal/repo"
)

type closeRecorder struct {
	repo.Storage
	closed bool
}

func (c *closeRecorder) Close() { c.closed = true }

func TestStoreOwnership(t *testing.T) {
	if !New(nil, nil, Postgres()).ownsDB {
		t.Fatal("New should own the bun database handle")
	}
	if NewBorrowed(nil, nil, Postgres()).ownsDB {
		t.Fatal("NewBorrowed must not own the bun database handle")
	}
}

func TestBorrowedStoreCloseDelegatesToLegacy(t *testing.T) {
	legacy := &closeRecorder{}
	NewBorrowed(nil, legacy, Postgres()).Close()
	if !legacy.closed {
		t.Fatal("borrowed Store must close the legacy owner")
	}
}

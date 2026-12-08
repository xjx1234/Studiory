package factory

import (
	"context"
	"testing"
	"time"

	"backend/internal/store"

	"go.uber.org/zap"
)

func TestOptionsMapping(t *testing.T) {
	opts := Options{
		MaxConns:         3,
		MinConns:         1,
		ConnMaxIdleTime:  2 * time.Minute,
		ConnMaxLifetime:  10 * time.Minute,
		StatementTimeout: 250 * time.Millisecond,
	}

	pg := postgresOptions(opts)
	wantPG := store.PostgresOptions{
		MaxConns:         3,
		MinConns:         1,
		MaxConnIdle:      2 * time.Minute,
		MaxConnLife:      10 * time.Minute,
		StatementTimeout: 250 * time.Millisecond,
	}
	if pg != wantPG {
		t.Fatalf("postgres options = %+v, want %+v", pg, wantPG)
	}

	my := mysqlOptions(opts)
	wantMySQL := store.MySQLOptions{
		MaxOpenConns:    3,
		MaxIdleConns:    1,
		ConnMaxIdleTime: 2 * time.Minute,
		ConnMaxLifetime: 10 * time.Minute,
	}
	if my != wantMySQL {
		t.Fatalf("mysql options = %+v, want %+v", my, wantMySQL)
	}
}

func TestSplitPGPool(t *testing.T) {
	tests := []struct {
		total  int
		bun    int
		legacy int
	}{
		{total: 2, bun: 1, legacy: 1},
		{total: 3, bun: 2, legacy: 1},
		{total: 4, bun: 3, legacy: 1},
		{total: 8, bun: 6, legacy: 2},
		{total: 16, bun: 12, legacy: 4},
		{total: 20, bun: 16, legacy: 4},
		{total: 50, bun: 46, legacy: 4},
	}
	for _, tt := range tests {
		bun, legacy, err := splitPGPool(tt.total)
		if err != nil {
			t.Fatalf("splitPGPool(%d): %v", tt.total, err)
		}
		if bun != tt.bun || legacy != tt.legacy {
			t.Fatalf("splitPGPool(%d) = bun %d legacy %d, want %d/%d",
				tt.total, bun, legacy, tt.bun, tt.legacy)
		}
		if bun+legacy != tt.total {
			t.Fatalf("splitPGPool(%d) total = %d, want %d", tt.total, bun+legacy, tt.total)
		}
	}

	for _, total := range []int{1, 0, -1} {
		if _, _, err := splitPGPool(total); err == nil {
			t.Fatalf("splitPGPool(%d) expected error", total)
		}
	}
}

func TestOpenRejectsTooSmallPGPool(t *testing.T) {
	db, err := Open(context.Background(), Options{Driver: DriverPostgres, MaxConns: 1}, zap.NewNop())
	if err == nil {
		db.Close()
		t.Fatal("expected error for DB_MAX_CONNS < 2")
	}
}

func TestOpenRejectsUnknownDriver(t *testing.T) {
	db, err := Open(context.Background(), Options{Driver: "sqlite"}, zap.NewNop())
	if err == nil {
		db.Close()
		t.Fatal("expected error for unsupported driver")
	}
}

func TestNilDBCloseIsSafe(t *testing.T) {
	var db *DB
	db.Close()
}

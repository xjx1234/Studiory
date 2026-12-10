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
		MaxOpenConns:     3,
		MaxIdleConns:     1,
		ConnMaxIdleTime:  2 * time.Minute,
		ConnMaxLifetime:  10 * time.Minute,
		StatementTimeout: 250 * time.Millisecond,
	}
	if my != wantMySQL {
		t.Fatalf("mysql options = %+v, want %+v", my, wantMySQL)
	}
}

func TestClampMinConns(t *testing.T) {
	tests := []struct{ min, max, want int }{
		{min: 2, max: 1, want: 1},
		{min: 1, max: 4, want: 1},
		{min: 0, max: 4, want: 0},
		{min: 2, max: 0, want: 2}, // MaxConns<=0 交给驱动默认值，不钳
		{min: 2, max: 2, want: 2},
	}
	for _, tt := range tests {
		if got := clampMinConns(tt.min, tt.max); got != tt.want {
			t.Fatalf("clampMinConns(%d, %d) = %d, want %d", tt.min, tt.max, got, tt.want)
		}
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

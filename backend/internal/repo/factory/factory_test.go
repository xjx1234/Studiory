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

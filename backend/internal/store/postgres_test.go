package store

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestApplyPostgresStatementTimeout(t *testing.T) {
	cfg, err := pgx.ParseConfig("postgres://user:pass@localhost:5432/app")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}

	applyPostgresStatementTimeout(cfg, 1500*time.Millisecond)
	if got := cfg.RuntimeParams["statement_timeout"]; got != "1500" {
		t.Fatalf("statement_timeout = %q, want 1500", got)
	}

	applyPostgresStatementTimeout(cfg, 0)
	if got := cfg.RuntimeParams["statement_timeout"]; got != "1500" {
		t.Fatalf("zero timeout must keep existing param, got %q", got)
	}

	plain, err := pgx.ParseConfig("postgres://user:pass@localhost:5432/app")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	applyPostgresStatementTimeout(plain, -time.Second)
	if _, ok := plain.RuntimeParams["statement_timeout"]; ok {
		t.Fatalf("negative timeout must not set statement_timeout: %v", plain.RuntimeParams)
	}
}

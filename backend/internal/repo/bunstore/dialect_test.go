package bunstore

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresDialect(t *testing.T) {
	d := Postgres()

	if got := d.updatedAtExpr(); got != "CURRENT_TIMESTAMP" {
		t.Fatalf("updatedAtExpr = %q", got)
	}
	if got := d.likeOp(); got != "ILIKE" {
		t.Fatalf("likeOp = %q", got)
	}
	if got := d.ciEqCond("email"); got != "lower(email) = lower(?)" {
		t.Fatalf("ciEqCond = %q", got)
	}

	if !d.uniqueViolation(&pgconn.PgError{Code: "23505"}) {
		t.Fatal("23505 must be a unique violation")
	}
	if d.uniqueViolation(&pgconn.PgError{Code: "23503"}) {
		t.Fatal("23503 must not be a unique violation")
	}
	if d.uniqueViolation(errors.New("boom")) {
		t.Fatal("generic errors must not be a unique violation")
	}
}

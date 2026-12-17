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
	if got := d.likeEscapeClause(); got != ` ESCAPE '\'` {
		t.Fatalf("likeEscapeClause = %q", got)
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

// TestLikePattern 钉住用户输入进入 LIKE 前的转义：未转义的 % / _ 会让
// 管理员的关键字查询退化为「匹配全部」或单字符通配。
func TestLikePattern(t *testing.T) {
	cases := map[string]string{
		"tester":   "%tester%",
		"100%":     `%100\%%`,
		"a_b":      `%a\_b%`,
		`back\slh`: `%back\\slh%`,
		"%":        `%\%%`,
		"_":        `%\_%`,
		"":         "%%",
	}
	for in, want := range cases {
		if got := likePattern(in); got != want {
			t.Errorf("likePattern(%q) = %q, want %q", in, got, want)
		}
	}
}

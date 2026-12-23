package bunstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/mysqldialect"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// 只记录 Bun 实际交给 database/sql 的语句，按用例返回一行或空结果。
// 不模拟 SQL 执行、事务或行锁；这些行为由双库 conformance 验证。
type recorder struct {
	queries  []string
	row      *singleRow
	affected int64
	err      error
}

func (r *recorder) Connect(context.Context) (driver.Conn, error) { return r, nil }
func (r *recorder) Driver() driver.Driver                        { return r }
func (r *recorder) Open(string) (driver.Conn, error)             { return r, nil }
func (*recorder) Close() error                                   { return nil }
func (*recorder) Begin() (driver.Tx, error)                      { return nil, errors.New("unexpected transaction") }
func (*recorder) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("unexpected prepare") }
func (r *recorder) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	r.queries = append(r.queries, q)
	return driver.RowsAffected(r.affected), r.err
}
func (r *recorder) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	if q == "SELECT version()" { // mysqldialect.Init 探测服务器功能
		return &singleRow{[]string{"version"}, []driver.Value{"8.4.0"}}, nil
	}
	r.queries = append(r.queries, q)
	if r.err != nil {
		return nil, r.err
	}
	if r.row == nil {
		return &singleRow{columns: []string{"id"}}, nil
	}
	row := *r.row
	return &row, nil
}

type singleRow struct {
	columns []string
	values  []driver.Value
}

func (r *singleRow) Columns() []string { return r.columns }
func (*singleRow) Close() error        { return nil }
func (r *singleRow) Next(dest []driver.Value) error {
	if r.values == nil {
		return io.EOF
	}
	copy(dest, r.values)
	r.values = nil
	return nil
}

// 每个子测试使用独立驱动和连接池，不注册全局 driver，也不打开套接字。
func eachDialect(t *testing.T, test func(*testing.T, *Store, *recorder)) {
	t.Helper()
	for _, name := range []string{"postgres", "mysql"} {
		t.Run(name, func(t *testing.T) {
			r := new(recorder)
			db := sql.OpenDB(r)
			db.SetMaxOpenConns(1)
			var s *Store
			if name == "postgres" {
				s = New(bun.NewDB(db, pgdialect.New()), Postgres())
			} else {
				s = New(bun.NewDB(db, mysqldialect.New()), MySQL())
			}
			t.Cleanup(s.Close)
			test(t, s, r)
		})
	}
}

func (r *recorder) take(t *testing.T, count int) []string {
	t.Helper()
	queries := r.queries
	r.queries = nil
	if len(queries) != count {
		t.Fatalf("want %d SQL statements, got %d: %v", count, len(queries), queries)
	}
	return queries
}

// 两个方言对标识符分别使用双引号与反引号，排序语义相同。
func withoutIdentQuotes(q string) string {
	return strings.NewReplacer("`", "", `"`, "").Replace(q)
}

func requireSQL(t *testing.T, q string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(q, part) {
			t.Fatalf("SQL missing %q:\n%s", part, q)
		}
	}
}

var (
	fixtureID   = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	otherID     = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	fixtureTime = time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.FixedZone("UTC+8", 8*60*60))
)

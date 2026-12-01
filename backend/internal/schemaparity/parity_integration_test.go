//go:build integration

package schemaparity

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"backend/internal/testutil/integration"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

// allowedPGOnlyIndexes 是 PG 独有索引机制（表达式 / 部分索引）的白名单，
// 条目必须是表达式索引，且须写明 MySQL 侧靠什么机制达成同等语义。
// 白名单之外出现表达式索引或部分索引都会让 dump 报错——对齐检查不接受
// 「看不懂就跳过」；反过来，白名单里的索引没被迁移产出也会报错提醒清理。
//
// users_email_lower_key 同时是「表达式 + 部分索引」（000005：
// lower(email) + WHERE email IS NOT NULL）。MySQL 侧没有对应的物理索引：
// utf8mb4_unicode_ci 的 UNIQUE(email) 天然大小写不敏感，且唯一索引允许多行
// NULL，两者语义等价。
var allowedPGOnlyIndexes = map[string]string{
	"users_email_lower_key": "000005 的 lower(email) 表达式 + WHERE email IS NOT NULL 部分索引；MySQL 侧由 utf8mb4_unicode_ci 排序规则实现同等语义",
}

// TestSchemaParity 分别启动 PG/MySQL 容器、应用各自的完整迁移链，然后
// 对比两侧终态结构。差异（表/列/类型/可空性/主键/索引/FK 动作）即失败。
func TestSchemaParity(t *testing.T) {
	ctx := context.Background()

	// 依次启动：两个容器一起跑在 2 vCPU runner 上初始化会互相拖慢，
	// 顺序启动的墙钟时间反而更稳（PG ~30s + MySQL ~60-90s）。
	pgEnv := integration.MustStartPostgres(ctx, t)
	t.Cleanup(func() { pgEnv.Close(ctx) })
	myEnv := integration.MustStartMySQL(ctx, t)
	t.Cleanup(func() { myEnv.Close(ctx) })

	pgDB, err := sql.Open("postgres", pgEnv.DSN)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	t.Cleanup(func() { _ = pgDB.Close() })
	myDB, err := sql.Open("mysql", myEnv.MigrationDSN)
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}
	t.Cleanup(func() { _ = myDB.Close() })

	pgSchema, err := dumpPostgresSchema(ctx, pgDB)
	if err != nil {
		t.Fatalf("dump postgres schema: %v", err)
	}
	mySchema, err := dumpMySQLSchema(ctx, myDB)
	if err != nil {
		t.Fatalf("dump mysql schema: %v", err)
	}

	// 防呆：dump 查询坏掉时不能以「空对空」通过。
	coreTables := []string{"users", "user_oauth", "todos", "admin_audit_logs"}
	for _, tbl := range coreTables {
		if pgSchema[tbl] == nil || mySchema[tbl] == nil {
			t.Fatalf("core table %q missing from dump (pg=%v mysql=%v)", tbl, pgSchema[tbl] != nil, mySchema[tbl] != nil)
		}
	}

	if diffs := compareSchemas(pgSchema, mySchema); len(diffs) > 0 {
		t.Fatalf("schema parity violations (%d):\n  %s", len(diffs), strings.Join(diffs, "\n  "))
	}
}

func ensureTable(s schemaDef, name string) *tableDef {
	tbl := s[name]
	if tbl == nil {
		tbl = &tableDef{Columns: map[string]columnDef{}}
		s[name] = tbl
	}
	return tbl
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}

func dumpPostgresSchema(ctx context.Context, db *sql.DB) (schemaDef, error) {
	schema := schemaDef{}

	if err := dumpPGColumns(ctx, db, schema); err != nil {
		return nil, err
	}
	if err := dumpPGPrimaryKeys(ctx, db, schema); err != nil {
		return nil, err
	}
	if err := dumpPGIndexes(ctx, db, schema); err != nil {
		return nil, err
	}
	if err := dumpPGForeignKeys(ctx, db, schema); err != nil {
		return nil, err
	}
	return schema, nil
}

func dumpPGColumns(ctx context.Context, db *sql.DB, schema schemaDef) error {
	rows, err := db.QueryContext(ctx, `
		SELECT table_name, column_name, udt_name, character_maximum_length, is_nullable
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name <> 'schema_migrations'
		ORDER BY table_name, ordinal_position`)
	if err != nil {
		return fmt.Errorf("query pg columns: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tbl, col, udt, nullable string
		var maxLen sql.NullInt64
		if err := rows.Scan(&tbl, &col, &udt, &maxLen, &nullable); err != nil {
			return fmt.Errorf("scan pg column: %w", err)
		}
		ensureTable(schema, tbl).Columns[col] = columnDef{
			Type:     canonicalPGType(udt, nullInt64Ptr(maxLen)),
			Nullable: nullable == "YES",
		}
	}
	return rows.Err()
}

func dumpPGPrimaryKeys(ctx context.Context, db *sql.DB, schema schemaDef) error {
	rows, err := db.QueryContext(ctx, `
		SELECT tc.table_name, kcu.column_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
		  ON kcu.constraint_schema = tc.constraint_schema
		 AND kcu.constraint_name = tc.constraint_name
		 AND kcu.table_name = tc.table_name
		WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = 'public'
		  AND tc.table_name <> 'schema_migrations'
		ORDER BY tc.table_name, kcu.ordinal_position`)
	if err != nil {
		return fmt.Errorf("query pg primary keys: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tbl, col string
		if err := rows.Scan(&tbl, &col); err != nil {
			return fmt.Errorf("scan pg primary key: %w", err)
		}
		tblDef := ensureTable(schema, tbl)
		tblDef.PK = append(tblDef.PK, col)
	}
	return rows.Err()
}

// dumpPGIndexes 收集非主键索引的列序与升降序。
// indkey/indoption 按下标 1:1 配对（parallel unnest），attname 为 NULL 表示表达式列。
func dumpPGIndexes(ctx context.Context, db *sql.DB, schema schemaDef) error {
	rows, err := db.QueryContext(ctx, `
		SELECT t.relname AS tbl,
		       i.relname AS idx,
		       ix.indisunique AS uniq,
		       COALESCE(pg_get_expr(ix.indpred, ix.indrelid), '') AS pred,
		       k.ord::int AS ord,
		       a.attname AS col,
		       (o.opt & 1) AS isdesc
		FROM pg_index ix
		JOIN pg_class t ON t.oid = ix.indrelid
		JOIN pg_class i ON i.oid = ix.indexrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN LATERAL unnest(ix.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord) ON k.ord <= ix.indnkeyatts
		JOIN LATERAL unnest(ix.indoption::int2[]) WITH ORDINALITY AS o(opt, ord) ON o.ord = k.ord
		LEFT JOIN pg_attribute a ON a.attrelid = ix.indrelid AND a.attnum = k.attnum AND NOT a.attisdropped
		WHERE n.nspname = 'public'
		  AND NOT ix.indisprimary
		  AND t.relname <> 'schema_migrations'
		ORDER BY t.relname, i.relname, k.ord`)
	if err != nil {
		return fmt.Errorf("query pg indexes: %w", err)
	}
	defer rows.Close()

	type indexAcc struct {
		table      string
		name       string
		unique     bool
		predicate  string
		expression bool
		columns    []string
	}
	accs := map[string]*indexAcc{}

	for rows.Next() {
		var (
			acc  indexAcc
			ord  int
			col  sql.NullString
			desc int64
		)
		if err := rows.Scan(&acc.table, &acc.name, &acc.unique, &acc.predicate, &ord, &col, &desc); err != nil {
			return fmt.Errorf("scan pg index: %w", err)
		}

		key := acc.table + "\x00" + acc.name
		cur := accs[key]
		if cur == nil {
			cur = &indexAcc{table: acc.table, name: acc.name, unique: acc.unique, predicate: acc.predicate}
			accs[key] = cur
		}
		if !col.Valid {
			cur.expression = true
			continue
		}
		column := col.String
		if desc == 1 {
			column += " DESC"
		}
		cur.columns = append(cur.columns, column)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("scan pg index: %w", err)
	}

	seenAllowlisted := map[string]bool{}
	for _, cur := range accs {
		skip, err := classifyPGIndex(pgIndexInfo{
			Table:      cur.table,
			Name:       cur.name,
			Unique:     cur.unique,
			Predicate:  cur.predicate,
			Expression: cur.expression,
			Columns:    cur.columns,
		}, allowedPGOnlyIndexes)
		if err != nil {
			return err
		}
		if skip {
			seenAllowlisted[cur.name] = true
			continue
		}
		tblDef := ensureTable(schema, cur.table)
		tblDef.Indexes = append(tblDef.Indexes, indexDef{Unique: cur.unique, Columns: cur.columns})
	}
	for _, name := range sortedKeys(allowedPGOnlyIndexes) {
		if !seenAllowlisted[name] {
			return fmt.Errorf("allowlisted PG-only index %q was not produced by migrations; update allowedPGOnlyIndexes", name)
		}
	}
	return nil
}

func dumpPGForeignKeys(ctx context.Context, db *sql.DB, schema schemaDef) error {
	rows, err := db.QueryContext(ctx, `
		SELECT t.relname AS tbl,
		       c.conname AS name,
		       r.relname AS ref_tbl,
		       c.confdeltype::text AS del,
		       c.confupdtype::text AS upd,
		       lk.ord::int AS ord,
		       la.attname AS col,
		       ra.attname AS refcol
		FROM pg_constraint c
		JOIN pg_class t ON t.oid = c.conrelid
		JOIN pg_class r ON r.oid = c.confrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS lk(attnum, ord) ON true
		JOIN LATERAL unnest(c.confkey) WITH ORDINALITY AS rk(attnum, ord) ON rk.ord = lk.ord
		JOIN pg_attribute la ON la.attrelid = c.conrelid AND la.attnum = lk.attnum
		JOIN pg_attribute ra ON ra.attrelid = c.confrelid AND ra.attnum = rk.attnum
		WHERE c.contype = 'f' AND n.nspname = 'public'
		ORDER BY t.relname, c.conname, lk.ord`)
	if err != nil {
		return fmt.Errorf("query pg foreign keys: %w", err)
	}
	defer rows.Close()

	type fkAcc struct {
		fk  *fkDef
		key string
	}
	accs := map[string]*fkAcc{}

	for rows.Next() {
		var (
			tbl, name, refTbl, del, upd string
			ord                         int
			col, refCol                 string
		)
		if err := rows.Scan(&tbl, &name, &refTbl, &del, &upd, &ord, &col, &refCol); err != nil {
			return fmt.Errorf("scan pg foreign key: %w", err)
		}

		key := tbl + "\x00" + name
		cur := accs[key]
		if cur == nil {
			cur = &fkAcc{
				fk: &fkDef{
					RefTable: refTbl,
					OnDelete: normalizeFKActionPG(del),
					OnUpdate: normalizeFKActionPG(upd),
				},
				key: tbl,
			}
			accs[key] = cur
		}
		cur.fk.Columns = append(cur.fk.Columns, col)
		cur.fk.RefColumns = append(cur.fk.RefColumns, refCol)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("scan pg foreign key: %w", err)
	}

	for _, cur := range accs {
		tblDef := ensureTable(schema, cur.key)
		tblDef.FKs = append(tblDef.FKs, *cur.fk)
	}
	return nil
}

func dumpMySQLSchema(ctx context.Context, db *sql.DB) (schemaDef, error) {
	schema := schemaDef{}

	if err := dumpMySQLColumns(ctx, db, schema); err != nil {
		return nil, err
	}
	if err := dumpMySQLPrimaryKeys(ctx, db, schema); err != nil {
		return nil, err
	}
	if err := dumpMySQLIndexes(ctx, db, schema); err != nil {
		return nil, err
	}
	if err := dumpMySQLForeignKeys(ctx, db, schema); err != nil {
		return nil, err
	}
	return schema, nil
}

func dumpMySQLColumns(ctx context.Context, db *sql.DB, schema schemaDef) error {
	rows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, CHARACTER_MAXIMUM_LENGTH, IS_NULLABLE
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME <> 'schema_migrations'
		ORDER BY TABLE_NAME, ORDINAL_POSITION`)
	if err != nil {
		return fmt.Errorf("query mysql columns: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tbl, col, dataType, columnType, nullable string
		var maxLen sql.NullInt64
		if err := rows.Scan(&tbl, &col, &dataType, &columnType, &maxLen, &nullable); err != nil {
			return fmt.Errorf("scan mysql column: %w", err)
		}
		ensureTable(schema, tbl).Columns[col] = columnDef{
			Type:     canonicalMySQLType(dataType, columnType, nullInt64Ptr(maxLen)),
			Nullable: nullable == "YES",
		}
	}
	return rows.Err()
}

func dumpMySQLPrimaryKeys(ctx context.Context, db *sql.DB, schema schemaDef) error {
	rows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, COLUMN_NAME
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND INDEX_NAME = 'PRIMARY'
		  AND TABLE_NAME <> 'schema_migrations'
		ORDER BY TABLE_NAME, SEQ_IN_INDEX`)
	if err != nil {
		return fmt.Errorf("query mysql primary keys: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tbl, col string
		if err := rows.Scan(&tbl, &col); err != nil {
			return fmt.Errorf("scan mysql primary key: %w", err)
		}
		tblDef := ensureTable(schema, tbl)
		tblDef.PK = append(tblDef.PK, col)
	}
	return rows.Err()
}

func dumpMySQLIndexes(ctx context.Context, db *sql.DB, schema schemaDef) error {
	rows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, INDEX_NAME, NON_UNIQUE, SEQ_IN_INDEX, COLUMN_NAME, COLLATION, EXPRESSION
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND INDEX_NAME <> 'PRIMARY' AND TABLE_NAME <> 'schema_migrations'
		ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX`)
	if err != nil {
		return fmt.Errorf("query mysql indexes: %w", err)
	}
	defer rows.Close()

	type indexAcc struct {
		unique  bool
		columns []string
	}
	accs := map[string]*indexAcc{}
	order := []string{}

	for rows.Next() {
		var (
			tbl, name string
			nonUnique int
			seq       int
			col       sql.NullString
			collation sql.NullString
			expr      sql.NullString
		)
		if err := rows.Scan(&tbl, &name, &nonUnique, &seq, &col, &collation, &expr); err != nil {
			return fmt.Errorf("scan mysql index: %w", err)
		}
		if expr.Valid && expr.String != "" {
			return fmt.Errorf("functional index %q on %q is outside the parity contract; extend the check with a documented reason", name, tbl)
		}
		if !col.Valid {
			return fmt.Errorf("index %q on %q has a NULL column without EXPRESSION; cannot compare it", name, tbl)
		}

		key := tbl + "\x00" + name
		cur := accs[key]
		if cur == nil {
			cur = &indexAcc{unique: nonUnique == 0}
			accs[key] = cur
			order = append(order, key)
		}
		column := col.String
		if collation.Valid && collation.String == "D" {
			column += " DESC"
		}
		cur.columns = append(cur.columns, column)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("scan mysql index: %w", err)
	}

	for _, key := range order {
		tbl := strings.SplitN(key, "\x00", 2)[0]
		tblDef := ensureTable(schema, tbl)
		tblDef.Indexes = append(tblDef.Indexes, indexDef{Unique: accs[key].unique, Columns: accs[key].columns})
	}
	return nil
}

func dumpMySQLForeignKeys(ctx context.Context, db *sql.DB, schema schemaDef) error {
	rows, err := db.QueryContext(ctx, `
		SELECT kcu.TABLE_NAME, kcu.CONSTRAINT_NAME, kcu.COLUMN_NAME,
		       kcu.REFERENCED_TABLE_NAME, kcu.REFERENCED_COLUMN_NAME,
		       rc.DELETE_RULE, rc.UPDATE_RULE
		FROM information_schema.KEY_COLUMN_USAGE kcu
		JOIN information_schema.REFERENTIAL_CONSTRAINTS rc
		  ON rc.CONSTRAINT_SCHEMA = kcu.CONSTRAINT_SCHEMA
		 AND rc.CONSTRAINT_NAME = kcu.CONSTRAINT_NAME
		 AND rc.TABLE_NAME = kcu.TABLE_NAME
		WHERE kcu.TABLE_SCHEMA = DATABASE() AND kcu.REFERENCED_TABLE_NAME IS NOT NULL
		ORDER BY kcu.TABLE_NAME, kcu.CONSTRAINT_NAME, kcu.ORDINAL_POSITION`)
	if err != nil {
		return fmt.Errorf("query mysql foreign keys: %w", err)
	}
	defer rows.Close()

	type fkAcc struct {
		fk  *fkDef
		tbl string
	}
	accs := map[string]*fkAcc{}
	order := []string{}

	for rows.Next() {
		var (
			tbl, name, col, refTbl, refCol string
			delRule, updRule               string
		)
		if err := rows.Scan(&tbl, &name, &col, &refTbl, &refCol, &delRule, &updRule); err != nil {
			return fmt.Errorf("scan mysql foreign key: %w", err)
		}

		key := tbl + "\x00" + name
		cur := accs[key]
		if cur == nil {
			cur = &fkAcc{
				fk: &fkDef{
					RefTable: refTbl,
					OnDelete: normalizeFKActionMySQL(delRule),
					OnUpdate: normalizeFKActionMySQL(updRule),
				},
				tbl: tbl,
			}
			accs[key] = cur
			order = append(order, key)
		}
		cur.fk.Columns = append(cur.fk.Columns, col)
		cur.fk.RefColumns = append(cur.fk.RefColumns, refCol)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("scan mysql foreign key: %w", err)
	}

	for _, key := range order {
		tblDef := ensureTable(schema, accs[key].tbl)
		tblDef.FKs = append(tblDef.FKs, *accs[key].fk)
	}
	return nil
}

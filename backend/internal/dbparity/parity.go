// Package dbparity 校验 PostgreSQL 与 MySQL 两套迁移终态的对齐：结构同形
// （本文件）与行为同义（behavior_integration_test.go）。结构对齐证明不了
// 语义等价——PG 000005 与 MySQL 000003 之间的邮箱清洗缺口期间，结构比对
// 一直是绿的——所以行为断言按「同一场景跑两引擎、比对结果」单独覆盖。
//
// 本文件只含纯逻辑（类型归一、结构比对），不依赖 Docker；查询两侧
// information_schema 的集成测试在 parity_integration_test.go（//go:build integration）。
//
// 比对范围（刻意收窄，避免把实现细节当成契约）：
//   - 表集合、列集合、列语义类型、可空性；
//   - 主键列序；
//   - 索引：唯一性与列序（含升降序）作为集合比对，不比对索引/约束名；
//   - 外键：列序、引用表/列、ON DELETE / ON UPDATE 动作，不比对约束名。
//
// 不在比对范围（两侧合法差异，见 Compare 的调用方注释）：
//   - 默认值：MySQL 没有 gen_random_uuid() 等价物，UUID 由服务端生成；
//     时间默认值的表达式写法也不同。
//   - CHECK 约束：两侧表达同一语义的语法差异大（如 IN 列表 vs 展开），
//     语义由各自的集成测试（TestCheckConstraints）兜底。
//   - 字符集/排序规则：MySQL 仅 email 保留 utf8mb4_unicode_ci（对应 PG 000005 的
//     lower(email) 表达式索引）；password_hash/open_id/provider/role/status 使用
//     utf8mb4_bin，与 PG 的大小写敏感语义一致。
package dbparity

import (
	"fmt"
	"sort"
	"strings"
)

type columnDef struct {
	Type     string
	Nullable bool
}

// indexDef 以唯一性 + 列序（含 DESC 后缀）描述索引；名字不参与比对。
type indexDef struct {
	Unique  bool
	Columns []string
}

type fkDef struct {
	Columns    []string
	RefTable   string
	RefColumns []string
	OnDelete   string
	OnUpdate   string
}

type tableDef struct {
	Columns map[string]columnDef
	PK      []string
	Indexes []indexDef
	FKs     []fkDef
}

// schemaDef 表名 → 表结构。
type schemaDef map[string]*tableDef

// canonicalPGType 把 information_schema 的 udt_name 归一为语义类型名；
// MySQL 侧的存储形态在 canonicalMySQLType 映射到同一名字。
func canonicalPGType(udtName string, maxLen *int64) string {
	switch udtName {
	case "uuid", "timestamptz", "bool", "jsonb":
		return udtName
	case "int4":
		// PG 的 INTEGER 在 udt_name 里叫 int4，MySQL 侧 columnType 就是 int。
		return "int"
	case "int8":
		// 同理：PG 的 BIGINT 是 int8，MySQL 侧是 bigint。
		return "bigint"
	case "varchar":
		if maxLen == nil {
			return "varchar"
		}
		return fmt.Sprintf("varchar(%d)", *maxLen)
	default:
		return udtName
	}
}

// canonicalMySQLType 把 MySQL 的 DATA_TYPE/COLUMN_TYPE 映射为与 PG 相同的语义类型。
// 等价对：CHAR(36)↔UUID、DATETIME(6)↔TIMESTAMPTZ、TINYINT(1)↔BOOLEAN、JSON↔JSONB。
//
// 注意：仓库里 CHAR(36) 目前只用于 UUID 列；若将来出现真正的 CHAR(36) 业务列，
// 需要按列收窄这里的映射，否则会被误当作 UUID 通过比对。
func canonicalMySQLType(dataType, columnType string, maxLen *int64) string {
	switch dataType {
	case "char":
		if columnType == "char(36)" {
			return "uuid"
		}
		return columnType
	case "datetime":
		if columnType == "datetime(6)" {
			return "timestamptz"
		}
		return columnType
	case "tinyint":
		if columnType == "tinyint(1)" {
			return "bool"
		}
		return columnType
	case "json":
		return "jsonb"
	case "varchar":
		if maxLen == nil {
			return "varchar"
		}
		return fmt.Sprintf("varchar(%d)", *maxLen)
	default:
		return columnType
	}
}

// normalizeFKActionPG 归一 PG 的外键动作单字母代码（pg_constraint.confdeltype/confupdtype）。
func normalizeFKActionPG(code string) string {
	switch code {
	case "a", "r":
		// NO ACTION 与 RESTRICT 在两个引擎里语义等价（检查时机差异不影响最终
		// 数据一致性），统一成 NO ACTION，避免 MySQL 侧 RESTRICT 写法造成假差异。
		return "NO ACTION"
	case "c":
		return "CASCADE"
	case "n":
		return "SET NULL"
	case "d":
		return "SET DEFAULT"
	default:
		return "UNKNOWN(" + code + ")"
	}
}

// normalizeFKActionMySQL 归一 MySQL REFERENTIAL_CONSTRAINTS 的规则名。
func normalizeFKActionMySQL(rule string) string {
	switch strings.ToUpper(strings.TrimSpace(rule)) {
	case "RESTRICT", "NO ACTION":
		return "NO ACTION"
	case "CASCADE":
		return "CASCADE"
	case "SET NULL":
		return "SET NULL"
	case "SET DEFAULT":
		return "SET DEFAULT"
	default:
		return "UNKNOWN(" + rule + ")"
	}
}

// pgIndexInfo 是 dump 出的单条 PG 索引，含白名单判定所需信息。
type pgIndexInfo struct {
	Table      string
	Name       string
	Unique     bool
	Predicate  string
	Expression bool
	Columns    []string
}

// classifyPGIndex 判定单条 PG 索引是否参与对齐比对。
//
// 判定顺序有讲究：白名单必须先于「表达式/部分索引一律拒绝」。已知的 PG 独有
// 索引往往两种机制叠加——users_email_lower_key 就是 lower(email) 表达式 +
// WHERE email IS NOT NULL 谓词；先查谓词会把白名单项当普通部分索引拒掉。
func classifyPGIndex(idx pgIndexInfo, allowlist map[string]string) (skip bool, err error) {
	if reason, ok := allowlist[idx.Name]; ok {
		if !idx.Expression {
			return false, fmt.Errorf("allowlisted index %q on %q is not an expression index; update the allowlist (reason: %s)", idx.Name, idx.Table, reason)
		}
		return true, nil
	}
	if idx.Expression {
		return false, fmt.Errorf("expression index %q on %q is outside the parity contract; extend the allowlist with a documented reason", idx.Name, idx.Table)
	}
	if idx.Predicate != "" {
		return false, fmt.Errorf("partial index %q on %q has no MySQL equivalent and is outside the parity contract; extend classifyPGIndex with a documented reason", idx.Name, idx.Table)
	}
	return false, nil
}

func indexKey(idx indexDef) string {
	return fmt.Sprintf("unique=%t (%s)", idx.Unique, strings.Join(idx.Columns, ", "))
}

func fkKey(fk fkDef) string {
	return fmt.Sprintf("(%s) -> %s(%s) ON DELETE %s ON UPDATE %s",
		strings.Join(fk.Columns, ", "),
		fk.RefTable,
		strings.Join(fk.RefColumns, ", "),
		fk.OnDelete,
		fk.OnUpdate,
	)
}

// compareSchemas 返回两套结构之间的差异描述，空切片表示对齐。
func compareSchemas(pg, my schemaDef) []string {
	var diffs []string

	tables := map[string]bool{}
	for name := range pg {
		tables[name] = true
	}
	for name := range my {
		tables[name] = true
	}

	for _, tbl := range sortedKeys(tables) {
		a, b := pg[tbl], my[tbl]
		switch {
		case a == nil:
			diffs = append(diffs, fmt.Sprintf("table %s: missing in postgres", tbl))
			continue
		case b == nil:
			diffs = append(diffs, fmt.Sprintf("table %s: missing in mysql", tbl))
			continue
		}

		cols := map[string]bool{}
		for name := range a.Columns {
			cols[name] = true
		}
		for name := range b.Columns {
			cols[name] = true
		}
		for _, col := range sortedKeys(cols) {
			ca, oka := a.Columns[col]
			cb, okb := b.Columns[col]
			switch {
			case !oka:
				diffs = append(diffs, fmt.Sprintf("table %s column %s: missing in postgres", tbl, col))
			case !okb:
				diffs = append(diffs, fmt.Sprintf("table %s column %s: missing in mysql", tbl, col))
			default:
				if ca.Type != cb.Type {
					diffs = append(diffs, fmt.Sprintf("table %s column %s: type pg=%s mysql=%s", tbl, col, ca.Type, cb.Type))
				}
				if ca.Nullable != cb.Nullable {
					diffs = append(diffs, fmt.Sprintf("table %s column %s: nullable pg=%v mysql=%v", tbl, col, ca.Nullable, cb.Nullable))
				}
			}
		}

		if !equalStrings(a.PK, b.PK) {
			diffs = append(diffs, fmt.Sprintf("table %s: primary key pg=(%s) mysql=(%s)",
				tbl, strings.Join(a.PK, ", "), strings.Join(b.PK, ", ")))
		}

		diffs = append(diffs, diffMultiset(tbl, "index", indexKeys(a.Indexes), indexKeys(b.Indexes))...)
		diffs = append(diffs, diffMultiset(tbl, "foreign key", fkKeys(a.FKs), fkKeys(b.FKs))...)
	}

	sort.Strings(diffs)
	return diffs
}

// diffMultiset 按集合语义比对（顺序无关，重复项计数）。
func diffMultiset(table, kind string, pg, my []string) []string {
	pgCount := map[string]int{}
	myCount := map[string]int{}
	for _, k := range pg {
		pgCount[k]++
	}
	for _, k := range my {
		myCount[k]++
	}

	var diffs []string
	for _, k := range sortedKeys(pgCount) {
		if n := pgCount[k] - myCount[k]; n > 0 {
			diffs = append(diffs, fmt.Sprintf("table %s: %s %s only in postgres", table, kind, k))
		}
	}
	for _, k := range sortedKeys(myCount) {
		if n := myCount[k] - pgCount[k]; n > 0 {
			diffs = append(diffs, fmt.Sprintf("table %s: %s %s only in mysql", table, kind, k))
		}
	}
	return diffs
}

func indexKeys(idxs []indexDef) []string {
	keys := make([]string, len(idxs))
	for i, idx := range idxs {
		keys[i] = indexKey(idx)
	}
	return keys
}

func fkKeys(fks []fkDef) []string {
	keys := make([]string, len(fks))
	for i, fk := range fks {
		keys[i] = fkKey(fk)
	}
	return keys
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

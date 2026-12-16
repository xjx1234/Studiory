package dbparity

import (
	"strings"
	"testing"
)

func int64Ptr(v int64) *int64 { return &v }

func TestTypeCanonicalization(t *testing.T) {
	tests := []struct {
		name       string
		pgUDT      string
		pgMaxLen   *int64
		myDataType string
		myColType  string
		myMaxLen   *int64
	}{
		{"uuid", "uuid", nil, "char", "char(36)", int64Ptr(36)},
		{"timestamptz", "timestamptz", nil, "datetime", "datetime(6)", nil},
		{"bool", "bool", nil, "tinyint", "tinyint(1)", nil},
		{"jsonb", "jsonb", nil, "json", "json", nil},
		{"varchar", "varchar", int64Ptr(255), "varchar", "varchar(255)", int64Ptr(255)},
		{"int", "int4", nil, "int", "int", nil},
		{"bigint", "int8", nil, "bigint", "bigint", nil},
		{"text", "text", nil, "text", "text", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pg := canonicalPGType(tt.pgUDT, tt.pgMaxLen)
			my := canonicalMySQLType(tt.myDataType, tt.myColType, tt.myMaxLen)
			if pg != my {
				t.Errorf("canonical type mismatch: pg=%q mysql=%q, want equal", pg, my)
			}
		})
	}
}

func TestCanonicalizationFlagsDrift(t *testing.T) {
	// 精度不同的 datetime 不得被当成 timestamptz 等价
	if got := canonicalMySQLType("datetime", "datetime(0)", nil); got != "datetime(0)" {
		t.Errorf("datetime(0) canonical = %q, want datetime(0)", got)
	}
	// 真 CHAR(n≠36) 不得被当成 uuid
	if got := canonicalMySQLType("char", "char(10)", int64Ptr(10)); got != "char(10)" {
		t.Errorf("char(10) canonical = %q, want char(10)", got)
	}
	// 有界 varchar 与无界 varchar 必须可区分
	if got := canonicalPGType("varchar", nil); got != "varchar" {
		t.Errorf("unbounded varchar canonical = %q, want varchar", got)
	}
}

func TestFKActionNormalization(t *testing.T) {
	pairs := [][2]string{
		{normalizeFKActionPG("a"), normalizeFKActionMySQL("NO ACTION")},
		{normalizeFKActionPG("r"), normalizeFKActionMySQL("RESTRICT")},
		{normalizeFKActionPG("c"), normalizeFKActionMySQL("CASCADE")},
		{normalizeFKActionPG("n"), normalizeFKActionMySQL("SET NULL")},
	}
	for _, p := range pairs {
		if p[0] != p[1] {
			t.Errorf("FK action normalization mismatch: pg=%q mysql=%q", p[0], p[1])
		}
	}
	if got := normalizeFKActionPG("r"); got != "NO ACTION" {
		t.Errorf("RESTRICT canonical = %q, want NO ACTION", got)
	}
}

// TestClassifyPGIndex 锁死白名单与表达式/部分索引的判定顺序：
// users_email_lower_key 是「表达式 + WHERE 谓词」的组合，白名单必须先生效，
// 否则会被部分索引校验拒绝——ca6e3fd 初版正是栽在这里。
func TestClassifyPGIndex(t *testing.T) {
	allow := map[string]string{"users_email_lower_key": "test reason"}

	tests := []struct {
		name     string
		idx      pgIndexInfo
		wantSkip bool
		wantErr  string
	}{
		{
			name:     "白名单：表达式+部分索引直接跳过",
			idx:      pgIndexInfo{Table: "users", Name: "users_email_lower_key", Unique: true, Predicate: "email IS NOT NULL", Expression: true},
			wantSkip: true,
		},
		{
			name:     "白名单：纯表达式索引也跳过",
			idx:      pgIndexInfo{Table: "users", Name: "users_email_lower_key", Unique: true, Expression: true},
			wantSkip: true,
		},
		{
			name:    "白名单外的表达式索引报错",
			idx:     pgIndexInfo{Table: "users", Name: "idx_other", Expression: true},
			wantErr: "expression index",
		},
		{
			name:    "白名单外的部分索引报错",
			idx:     pgIndexInfo{Table: "users", Name: "idx_partial", Predicate: "deleted_at IS NULL"},
			wantErr: "partial index",
		},
		{
			name:    "白名单项不再是表达式索引报错",
			idx:     pgIndexInfo{Table: "users", Name: "users_email_lower_key", Predicate: "email IS NOT NULL"},
			wantErr: "not an expression index",
		},
		{
			name: "普通索引参与比对",
			idx:  pgIndexInfo{Table: "users", Name: "idx_created_at", Columns: []string{"created_at DESC"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skip, err := classifyPGIndex(tt.idx, allow)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want contains %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if skip != tt.wantSkip {
				t.Errorf("skip = %v, want %v", skip, tt.wantSkip)
			}
		})
	}
}

func baseSchema() schemaDef {
	return schemaDef{
		"users": &tableDef{
			Columns: map[string]columnDef{
				"id":       {Type: "uuid", Nullable: false},
				"nickname": {Type: "varchar(100)", Nullable: false},
			},
			PK: []string{"id"},
			Indexes: []indexDef{
				{Unique: false, Columns: []string{"created_at DESC"}},
			},
			FKs: []fkDef{},
		},
	}
}

func TestCompareEqual(t *testing.T) {
	if diffs := compareSchemas(baseSchema(), baseSchema()); len(diffs) != 0 {
		t.Errorf("identical schemas produced diffs: %v", diffs)
	}
}

func TestCompareDetectsDrift(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(s schemaDef)
		contains string
	}{
		{
			name: "missing table",
			mutate: func(s schemaDef) {
				delete(s, "users")
			},
			contains: "table users: missing in mysql",
		},
		{
			name: "type drift",
			mutate: func(s schemaDef) {
				s["users"].Columns["id"] = columnDef{Type: "varchar(36)", Nullable: false}
			},
			contains: "column id: type pg=uuid mysql=varchar(36)",
		},
		{
			name: "nullability drift",
			mutate: func(s schemaDef) {
				s["users"].Columns["nickname"] = columnDef{Type: "varchar(100)", Nullable: true}
			},
			contains: "column nickname: nullable pg=false mysql=true",
		},
		{
			name: "extra column",
			mutate: func(s schemaDef) {
				s["users"].Columns["legacy"] = columnDef{Type: "varchar(10)", Nullable: true}
			},
			contains: "column legacy: missing in postgres",
		},
		{
			name: "primary key order drift",
			mutate: func(s schemaDef) {
				s["users"].PK = []string{"nickname", "id"}
			},
			contains: "primary key pg=(id) mysql=(nickname, id)",
		},
		{
			name: "index direction drift",
			mutate: func(s schemaDef) {
				s["users"].Indexes = []indexDef{{Unique: false, Columns: []string{"created_at"}}}
			},
			contains: "index unique=false (created_at) only in mysql",
		},
		{
			name: "index uniqueness drift",
			mutate: func(s schemaDef) {
				s["users"].Indexes = []indexDef{{Unique: true, Columns: []string{"created_at DESC"}}}
			},
			contains: "index unique=true (created_at DESC) only in mysql",
		},
		{
			name: "foreign key action drift",
			mutate: func(s schemaDef) {
				s["users"].FKs = []fkDef{{
					Columns:    []string{"id"},
					RefTable:   "orgs",
					RefColumns: []string{"id"},
					OnDelete:   "CASCADE",
					OnUpdate:   "NO ACTION",
				}}
			},
			contains: "foreign key (id) -> orgs(id) ON DELETE CASCADE ON UPDATE NO ACTION only in mysql",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mutated := baseSchema()
			tt.mutate(mutated)
			diffs := compareSchemas(baseSchema(), mutated)
			joined := strings.Join(diffs, "\n")
			if !strings.Contains(joined, tt.contains) {
				t.Errorf("diffs = %v, want contains %q", diffs, tt.contains)
			}
		})
	}
}

func TestCompareTreatsRESTRICTAsNoAction(t *testing.T) {
	pg := baseSchema()
	pg["users"].FKs = []fkDef{{
		Columns:    []string{"id"},
		RefTable:   "orgs",
		RefColumns: []string{"id"},
		OnDelete:   normalizeFKActionPG("r"),
		OnUpdate:   normalizeFKActionPG("a"),
	}}
	my := baseSchema()
	my["users"].FKs = []fkDef{{
		Columns:    []string{"id"},
		RefTable:   "orgs",
		RefColumns: []string{"id"},
		OnDelete:   normalizeFKActionMySQL("RESTRICT"),
		OnUpdate:   normalizeFKActionMySQL("NO ACTION"),
	}}
	if diffs := compareSchemas(pg, my); len(diffs) != 0 {
		t.Errorf("RESTRICT vs NO ACTION produced diffs: %v", diffs)
	}
}

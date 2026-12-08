//go:build integration

package conformance

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
)

// auditRowText 是审计行的文本投影：uuid 与 JSON 列都按文本读出，
// 避免依赖各驱动对这两类值的 Scan 行为。
type auditRowText struct {
	operatorID sql.NullString
	targetID   sql.NullString
	action     string
	before     sql.NullString
	after      sql.NullString
	createdAt  time.Time
}

// readAuditRows 读出当前审计表全部行。每个 subtest 前 reset 已清空该表，
// 无参查询同时避开 PG/MySQL 的占位符差异。
func readAuditRows(t *testing.T, env Env) []auditRowText {
	t.Helper()

	query := fmt.Sprintf( //nolint:gosec // G201 误报：列名是固定字面量，投影片段由各方言 harness 提供，不含外部输入
		`SELECT %s, %s, action, %s, %s, created_at FROM admin_audit_logs`,
		env.ColumnText("operator_id"),
		env.ColumnText("target_id"),
		env.ColumnText("before_value"),
		env.ColumnText("after_value"),
	)
	rows, err := env.DB.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("query admin_audit_logs: %v", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			t.Errorf("close admin_audit_logs rows: %v", cerr)
		}
	}()

	var out []auditRowText
	for rows.Next() {
		var row auditRowText
		if err := rows.Scan(&row.operatorID, &row.targetID, &row.action,
			&row.before, &row.after, &row.createdAt); err != nil {
			t.Fatalf("scan admin_audit_logs: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate admin_audit_logs: %v", err)
	}
	return out
}

func mustCreateAudit(t *testing.T, env Env, entry *repo.AdminAuditLog) {
	t.Helper()
	if err := env.Storage.Audit().Create(context.Background(), entry); err != nil {
		t.Fatalf("create audit log: %v", err)
	}
}

// mustAuditRow 按 action 取行；显式失败避免零值行走后续断言产生误导性报错。
func mustAuditRow(t *testing.T, rows []auditRowText, action string) auditRowText {
	t.Helper()
	actions := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.action == action {
			return row
		}
		actions = append(actions, row.action)
	}
	slices.Sort(actions)
	t.Fatalf("missing audit row for action %q (got %v)", action, actions)
	return auditRowText{}
}

func assertAuditIDs(t *testing.T, row auditRowText, operatorID, targetID uuid.UUID) {
	t.Helper()
	if !row.operatorID.Valid || row.operatorID.String != operatorID.String() {
		t.Errorf("audit operator = %#v, want %v", row.operatorID, operatorID)
	}
	if !row.targetID.Valid || row.targetID.String != targetID.String() {
		t.Errorf("audit target = %#v, want %v", row.targetID, targetID)
	}
}

func testAuditCreateAppends(t *testing.T, env Env) {
	operator := createUser(t, env, repo.RoleAdmin)
	target := createUser(t, env, repo.RoleUser)

	mustCreateAudit(t, env, &repo.AdminAuditLog{
		OperatorID: &operator.ID,
		TargetID:   &target.ID,
		Action:     "user.role.update",
		Before:     map[string]string{"role": repo.RoleUser},
		After:      map[string]string{"role": repo.RoleAdmin},
	})
	mustCreateAudit(t, env, &repo.AdminAuditLog{
		OperatorID: &operator.ID,
		TargetID:   &target.ID,
		Action:     "user.status.update",
		Before:     map[string]string{"status": repo.StatusActive},
		After:      map[string]string{"status": repo.StatusDisabled},
	})

	rows := readAuditRows(t, env)
	if len(rows) != 2 {
		t.Fatalf("audit rows = %d, want 2 (append-only)", len(rows))
	}

	// 只比较单键 map 的文本：多键时键序与空白不保证跨引擎一致。
	// 期望文本依赖 pinned 引擎的 JSON 规范化输出——PG jsonb::text 与 MySQL 8.4
	// CAST(JSON AS CHAR) 均为 `{"key": "value"}`。若引擎升级后文本格式改变，
	// 应改为按 key 提取断言（PG ->> / MySQL JSON_UNQUOTE(JSON_EXTRACT(...))），
	// 而不是放宽这里的比较。
	role := mustAuditRow(t, rows, "user.role.update")
	assertAuditIDs(t, role, operator.ID, target.ID)
	if !role.before.Valid || role.before.String != `{"role": "user"}` {
		t.Errorf("role before = %#v, want %q", role.before, `{"role": "user"}`)
	}
	if !role.after.Valid || role.after.String != `{"role": "admin"}` {
		t.Errorf("role after = %#v, want %q", role.after, `{"role": "admin"}`)
	}

	status := mustAuditRow(t, rows, "user.status.update")
	assertAuditIDs(t, status, operator.ID, target.ID)
	if !status.before.Valid || status.before.String != `{"status": "active"}` {
		t.Errorf("status before = %#v, want %q", status.before, `{"status": "active"}`)
	}
	if !status.after.Valid || status.after.String != `{"status": "disabled"}` {
		t.Errorf("status after = %#v, want %q", status.after, `{"status": "disabled"}`)
	}
}

func testAuditNullableOperatorTarget(t *testing.T, env Env) {
	operator := createUser(t, env, repo.RoleAdmin)
	target := createUser(t, env, repo.RoleUser)

	// operator 为空（账号被物理删除后由外键 ON DELETE SET NULL 造成），target 有值。
	mustCreateAudit(t, env, &repo.AdminAuditLog{
		TargetID: &target.ID,
		Action:   "user.status.update",
		Before:   map[string]string{"status": repo.StatusActive},
		After:    map[string]string{"status": repo.StatusActive},
	})
	// 不针对具体用户的操作：target 为空，operator 有值。
	mustCreateAudit(t, env, &repo.AdminAuditLog{
		OperatorID: &operator.ID,
		Action:     "admin.export",
		Before:     map[string]string{"scope": "users"},
		After:      map[string]string{"scope": "users"},
	})

	rows := readAuditRows(t, env)
	if len(rows) != 2 {
		t.Fatalf("audit rows = %d, want 2", len(rows))
	}

	nullOperator := mustAuditRow(t, rows, "user.status.update")
	// 可空列必须保持 SQL NULL，不能被写成空字符串或 JSON null 文本。
	if nullOperator.operatorID.Valid {
		t.Errorf("operator = %q, want SQL NULL", nullOperator.operatorID.String)
	}
	if !nullOperator.targetID.Valid || nullOperator.targetID.String != target.ID.String() {
		t.Errorf("target = %#v, want %v", nullOperator.targetID, target.ID)
	}

	nullTarget := mustAuditRow(t, rows, "admin.export")
	if !nullTarget.operatorID.Valid || nullTarget.operatorID.String != operator.ID.String() {
		t.Errorf("operator = %#v, want %v", nullTarget.operatorID, operator.ID)
	}
	if nullTarget.targetID.Valid {
		t.Errorf("target = %q, want SQL NULL", nullTarget.targetID.String)
	}
}

func testAuditNilMapsWriteJSONNull(t *testing.T, env Env) {
	operator := createUser(t, env, repo.RoleAdmin)

	// Before/After 为 nil 时必须写成 JSON null（文本 "null"），而不是 SQL NULL：
	// 前者是合法的「没有变更字段」，后者会把「值就是空」和「没写这一列」混在一起。
	mustCreateAudit(t, env, &repo.AdminAuditLog{
		OperatorID: &operator.ID,
		Action:     "user.export",
	})

	rows := readAuditRows(t, env)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
	row := rows[0]
	if !row.before.Valid || row.before.String != "null" {
		t.Errorf("before = %#v, want JSON null text %q", row.before, "null")
	}
	if !row.after.Valid || row.after.String != "null" {
		t.Errorf("after = %#v, want JSON null text %q", row.after, "null")
	}
}

func testAuditCreatedAtFromDB(t *testing.T, env Env) {
	operator := createUser(t, env, repo.RoleAdmin)
	start := time.Now()

	// 哨兵时间戳：实现若把调用方提供的 CreatedAt 原样写入，落库值会停在 1970 年。
	// ADR 0002 决策 3 要求 INSERT 不写 created_at、交给库默认，因此该字段必须被忽略。
	// 说明：Go 侧 time.Now() 与库默认在外部行为上不可区分，本断言锁住的是
	// 「忽略调用方时间戳」这一可观察部分。
	sentinel := time.Unix(0, 0).UTC()
	mustCreateAudit(t, env, &repo.AdminAuditLog{
		OperatorID: &operator.ID,
		Action:     "user.status.update",
		Before:     map[string]string{"status": repo.StatusActive},
		After:      map[string]string{"status": repo.StatusActive},
		CreatedAt:  sentinel,
	})

	rows := readAuditRows(t, env)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
	// created_at 必须由库默认填充；容忍容器与宿主时钟的小偏差。
	createdAt := rows[0].createdAt
	if !createdAt.After(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("created_at = %v, caller sentinel %v was written instead of DB default", createdAt, sentinel)
	}
	if createdAt.Before(start.Add(-time.Minute)) || createdAt.After(time.Now().Add(time.Minute)) {
		t.Errorf("created_at = %v, want within one minute of %v", createdAt, start)
	}
}

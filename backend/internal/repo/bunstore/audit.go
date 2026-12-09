package bunstore

import (
	"context"
	"encoding/json"
	"errors"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type auditRepo struct {
	idb bun.IDB
}

var _ repo.AdminAuditRepo = (*auditRepo)(nil)

// Create 统一写路径：客户端 UUID + 显式列，created_at 交给库默认（ADR 0002 决策 3）。
// 调用方传入的 entry.ID 与 entry.CreatedAt 不生效（ID 恒为新生成，created_at 交给
// 库默认），与 legacy 一致；conformance 的 sentinel 用例锁定调用方时间戳被忽略。
// 错误不包装：审计写入没有 not-found 语义，与 legacy 两实现一致。
func (r *auditRepo) Create(ctx context.Context, entry *repo.AdminAuditLog) error {
	if entry == nil {
		return errors.New("audit log is nil")
	}
	before, err := encodeAuditValues(entry.Before)
	if err != nil {
		return err
	}
	after, err := encodeAuditValues(entry.After)
	if err != nil {
		return err
	}

	row := &auditRow{
		ID:          uuid.New(),
		OperatorID:  entry.OperatorID,
		TargetID:    entry.TargetID,
		Action:      entry.Action,
		BeforeValue: before,
		AfterValue:  after,
	}
	_, err = r.idb.NewInsert().
		Model(row).
		Column("id", "operator_id", "target_id", "action", "before_value", "after_value").
		Exec(ctx)
	return err
}

// encodeAuditValues 把变更字段序列化成 JSON 文本；nil map 写成 JSON null
// （文本 "null"，不是 SQL NULL）——与 legacy 两实现保持一致。
// 返回 json.RawMessage：模型字段带 type:jsonb 时 bun 会 json.Marshal 字段值，
// string/[]byte 会被再编码成 JSON 字符串，RawMessage 的 MarshalJSON 原样透传。
func encodeAuditValues(values map[string]string) (json.RawMessage, error) {
	if values == nil {
		return json.RawMessage("null"), nil
	}
	return json.Marshal(values)
}

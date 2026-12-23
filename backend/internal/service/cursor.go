package service

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"time"

	"backend/internal/repo"
	"backend/internal/service/domainerr"

	"github.com/google/uuid"
)

// CursorScope 绑定查询范围，防止游标误用。摘要不是签名，授权和行隔离必须独立执行。
type CursorScope string

func NewCursorScope(scope string) CursorScope {
	sum := sha256.Sum256([]byte(scope))
	return CursorScope(base64.RawURLEncoding.EncodeToString(sum[:]))
}

// OwnedCursorScope 使用模块路由名和规范化用户 ID，允许续页时改变批量大小。
func OwnedCursorScope(module string, userID uuid.UUID) CursorScope {
	return NewCursorScope("user/" + module + "\x00" + userID.String())
}

// 始终使用数据库的微秒排序键，不能从秒级展示时间重建。
const cursorTime = "2006-01-02T15:04:05.000000Z"

func (s CursorScope) Encode(p repo.ListPosition) string {
	raw := "v1|" + p.CreatedAt.UTC().Format(cursorTime) + "|" + p.ID.String() + "|" + string(s)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func (s CursorScope) Decode(token string) (*repo.ListPosition, error) {
	if token == "" {
		return nil, nil
	}
	invalid := domainerr.New(domainerr.CodeInvalidArgument, "invalid cursor")
	if len(token) > 160 || strings.ContainsAny(token, "\r\n") {
		return nil, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return nil, invalid
	}
	fields := strings.Split(string(raw), "|")
	if len(fields) != 4 || fields[0] != "v1" || fields[3] != string(s) {
		return nil, invalid
	}
	at, err := time.Parse(cursorTime, fields[1])
	if err != nil || at.Year() < 1000 || at.Format(cursorTime) != fields[1] {
		return nil, invalid
	}
	id, err := uuid.Parse(fields[2])
	if err != nil || id.String() != fields[2] {
		return nil, invalid
	}
	return &repo.ListPosition{CreatedAt: at, ID: id}, nil
}

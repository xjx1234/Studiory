//go:build integration

// Package migrations 把 SQL 迁移文件打进集成测试二进制：//go:embed 不能跨包
// 引用目录，所以 embed 声明必须和迁移文件同目录。只在 integration tag 下编译：
// 常规构建不该携带 SQL，也不该因为 mysql/ 目录调整（P1-1 若删）而挂。
// 生产 migrate 容器仍直接读该目录，file source 会忽略无法解析为迁移的文件。
package migrations

import "embed"

//go:embed *.sql mysql/*.sql
var FS embed.FS

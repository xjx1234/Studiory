// Package migrations 把 SQL 迁移文件打进测试二进制：//go:embed 不能跨包引用目录，
// 所以 embed 声明必须和迁移文件同目录。生产 migrate 容器仍直接读该目录，
// file source 会忽略无法解析为迁移命名的文件，本文件不影响部署侧。
package migrations

import "embed"

//go:embed *.sql mysql/*.sql
var FS embed.FS

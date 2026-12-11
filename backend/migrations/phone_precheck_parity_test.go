package migrations

import (
	"os"
	"strings"
	"testing"
)

// 000007 是冻结的历史迁移（scripts/check_migrations_immutable.sh 只允许新增文件），
// 它内嵌的撞号预检 CTE 与 scripts/check_phone_collisions.sql 只能维持两份拷贝，
// 物理合并被迁移不可变约束挡住。本测试对两份拷贝做空白归一化后的文本对照：
// 任何一侧单独改动都会在这里变红，不依赖数据库、随常规 go test 常驻执行。
// 语义口径另有行为级锁——黄金样例分别跑真实的 000007 与真实脚本，
// 见 scripts/migration_upgrade_test.sh 的 5 与 5b。
func TestPhonePrecheckSQLParity(t *testing.T) {
	const (
		migrationFile = "000007_identity_canonical_phone.up.sql"
		scriptFile    = "../../scripts/check_phone_collisions.sql"
	)

	migrationCTE := phonePrecheckCTE(t, migrationFile, readMigrationFile(t, migrationFile))
	scriptCTE := phonePrecheckCTE(t, scriptFile, readScriptFile(t, scriptFile))
	if migrationCTE != scriptCTE {
		t.Fatalf("000007 预检 CTE 与撞号预检脚本已漂移（空白归一化后对照）：\n"+
			"迁移侧：%s\n"+
			"脚本侧：%s\n"+
			"两处必须保持同一归一化逻辑，改一处就要同步另一处。", migrationCTE, scriptCTE)
	}
}

func readMigrationFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s: %v", path, err)
	}
	return string(raw)
}

// readScriptFile 读取仓库根下的 scripts/ 文件。backend 作为独立 module 单独拷贝
// （仓库根无 .git）时跳过对照；完整仓库检出中脚本缺失是真实故障，必须失败。
// 与 config.envdocs_test.go 的独立检出策略一致。
func readScriptFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if _, statErr := os.Stat("../../.git"); statErr == nil {
			t.Fatalf("仓库根存在 .git 但 %s 读取失败：%v（被移动或改名？）", path, err)
		}
		t.Skipf("未找到 %s 且仓库根无 .git（独立 module 检出）：跳过 CTE 文本对照", path)
	}
	return string(raw)
}

// phonePrecheckCTE 抽取两份拷贝共享的归一化片段：从「WITH digits AS (」到 cleaned
// CTE 收尾「FROM digits )」。先按空白切分再重连，抹掉 000007 嵌在 DO 块里带来的
// 缩进差异；dup/断言/UPDATE 之后的差异属各自职责，不在对照范围。
func phonePrecheckCTE(t *testing.T, name, sql string) string {
	t.Helper()
	norm := strings.Join(strings.Fields(sql), " ")
	const (
		startMark = "WITH digits AS ("
		endMark   = "FROM digits )"
	)
	start := strings.Index(norm, startMark)
	if start < 0 {
		t.Fatalf("%s 中找不到锚点 %q：CTE 被重写后请同步更新本测试", name, startMark)
	}
	end := strings.Index(norm[start:], endMark)
	if end < 0 {
		t.Fatalf("%s 中找不到 cleaned CTE 收尾锚点 %q：CTE 被重写后请同步更新本测试", name, endMark)
	}
	return norm[start : start+end+len(endMark)]
}

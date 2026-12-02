package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// envReadPattern 描述一种「直接读取环境变量」的代码形态。
// requireInTemplate 表示该变量是否应出现在 backend/.env.example（API 配置模板）：
// cmd/seed 的 CLI 变量在 .env 加载之前读取、只能从 shell 导出，故只要求进文档。
type envReadPattern struct {
	re                *regexp.Regexp
	requireInTemplate bool
}

var envReadPatterns = []envReadPattern{
	// os.Getenv / os.LookupEnv 字面量调用（如 CONFIG_PATH）。
	{regexp.MustCompile(`os\.(?:Getenv|LookupEnv)\("([A-Z][A-Z0-9_]*)"\)`), true},
	// cmd/seed 的 envOr 辅助函数（如 SEED_ADMIN_PASSWORD）。
	{regexp.MustCompile(`envOr\("([A-Z][A-Z0-9_]*)",`), false},
}

// directEnvReads 保存代码中直接读取的环境变量集合。
type directEnvReads struct {
	all        map[string]bool // 全部直接读取的变量（须进 docs/env-vars.md）
	inTemplate map[string]bool // 其中须进 backend/.env.example 的 API 配置项
}

// TestEnvVarsDocumented 防的是 N-11 那类漂移：代码里加了环境变量，文档/模板没跟上
// （DB_DRIVER 曾长期缺席 env-vars.md 与 .env.example）。按集合双向比对：
// 代码在用但文档没写（漏写）、文档写了但代码已删（过期）都会失败。
//
// 覆盖范围（本测试承诺的契约）：
//   - envBindings 中的显式绑定名；
//   - 非测试代码里 os.Getenv / os.LookupEnv / envOr 的字面量读取。
//
// 不在范围内：viper AutomaticEnv 按 YAML 键派生的别名（database.password →
// DATABASE_PASSWORD 等）。别名真实存在且优先级高于显式绑定，但不属于对外契约，
// docs/env-vars.md 已注明；若要纳入支持面，需先决定改配置加载还是改文档承诺。
func TestEnvVarsDocumented(t *testing.T) {
	moduleRoot := filepath.Join("..", "..")
	direct := scanDirectEnvReads(t, moduleRoot)

	// 锚点：扫描规则一旦失配（例如换了读取封装），集合会退化成「只比对
	// envBindings」，测试却依旧通过。这里显式防止静默失效。
	for _, anchor := range []string{"CONFIG_PATH", "SEED_ADMIN_PASSWORD"} {
		if !direct.all[anchor] {
			t.Fatalf("扫描未发现直接读取的 %s：envReadPatterns 已失效，请更新测试", anchor)
		}
	}

	docEnvs := make(map[string]bool, len(envBindings)+len(direct.all))
	for _, env := range envBindings {
		docEnvs[env] = true
	}
	for env := range direct.all {
		docEnvs[env] = true
	}

	templateEnvs := make(map[string]bool, len(envBindings)+len(direct.inTemplate))
	for _, env := range envBindings {
		templateEnvs[env] = true
	}
	for env := range direct.inTemplate {
		templateEnvs[env] = true
	}

	t.Run("docs/env-vars.md", func(t *testing.T) {
		documented := parseDocTableEnvs(t, filepath.Join(moduleRoot, "..", "docs", "env-vars.md"))
		assertEnvSets(t, "docs/env-vars.md", documented, docEnvs)
	})

	t.Run("backend/.env.example", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(moduleRoot, ".env.example"))
		if err != nil {
			t.Fatalf("读取 backend/.env.example: %v", err)
		}
		// backend/.env.example：行首（允许 `# ` 注释前缀）的 NAME= 形式。
		re := regexp.MustCompile(`(?m)^\s*#?\s*([A-Z][A-Z0-9_]*)\s*=`)
		documented := make(map[string]bool)
		for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
			documented[m[1]] = true
		}
		assertEnvSets(t, "backend/.env.example", documented, templateEnvs)
	})
}

// scanDirectEnvReads 扫描 backend 模块内非测试 Go 文件中直接读取环境变量的字面量。
// backend 是独立 module，包目录的上一级（../..）即 module 根。
func scanDirectEnvReads(t *testing.T, moduleRoot string) directEnvReads {
	t.Helper()
	res := directEnvReads{
		all:        make(map[string]bool),
		inTemplate: make(map[string]bool),
	}
	err := filepath.WalkDir(moduleRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "testdata":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, p := range envReadPatterns {
			for _, m := range p.re.FindAllStringSubmatch(string(raw), -1) {
				res.all[m[1]] = true
				if p.requireInTemplate {
					res.inTemplate[m[1]] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 %s 下直接读取的环境变量: %v", moduleRoot, err)
	}
	return res
}

// parseDocTableEnvs 只解析 Markdown 表格行首列里反引号包裹的变量名
// （支持 `NAME` 与 `NAME=value` 两种写法）。正文散文不参与，
// 避免未来正文出现 `TLS`、`HTTP` 等全大写词时被误判为废弃变量。
//
// backend 是独立 module：只拷贝 backend 运行时仓库文档不存在，跳过比对；
// 但仓库根标记（.git）存在而文档缺失，说明文档被移动或改名，必须失败。
func parseDocTableEnvs(t *testing.T, docsPath string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(docsPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("读取 %s: %v", docsPath, err)
		}
		repoRoot := filepath.Join(filepath.Dir(docsPath), "..")
		if _, statErr := os.Stat(filepath.Join(repoRoot, ".git")); statErr == nil {
			t.Fatalf("仓库根存在 .git 但 %s 缺失：文档被移动或改名？(%v)", docsPath, err)
		}
		t.Skipf("未找到 %s（独立模块检出？），跳过文档比对", docsPath)
	}

	token := regexp.MustCompile("`([A-Z][A-Z0-9_]*)(?:=[^`]*)?`")
	envs := make(map[string]bool)
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 3 {
			continue // 需要至少「首列 + 一个内容列」
		}
		for _, m := range token.FindAllStringSubmatch(cells[1], -1) {
			envs[m[1]] = true
		}
	}
	return envs
}

// assertEnvSets 双向比对 expected 与 documented，两者必须完全一致。
func assertEnvSets(t *testing.T, surface string, documented, expected map[string]bool) {
	t.Helper()
	var missing, stale []string
	for env := range expected {
		if !documented[env] {
			missing = append(missing, env)
		}
	}
	for env := range documented {
		if !expected[env] {
			stale = append(stale, env)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) > 0 {
		t.Errorf("%s 缺少代码在用的环境变量（补进文档/模板）：%v", surface, missing)
	}
	if len(stale) > 0 {
		t.Errorf("%s 中的环境变量代码已不再使用（删除或核对拼写）：%v", surface, stale)
	}
}

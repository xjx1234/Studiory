package config

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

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
//   - 非测试代码里 os.Getenv / os.LookupEnv / envOr 的字面量读取
//     （AST 精确匹配调用，注释或字符串里出现的同名文本不算）。
//
// 文档侧约定：变量名需出现在表格首列（`NAME` 或 `NAME=value`）；其他单元格
// 只认无歧义的 `NAME=value` 写法（裸大写词如 `TLS` 可能是术语，不算）；
// 正文散文不参与。独立 module 检出（无仓库 .git）时跳过 docs 比对，
// 覆盖降为仅 backend/.env.example。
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
			t.Fatalf("扫描未发现直接读取的 %s：scanDirectEnvReads 支持的调用形态已失配，请更新测试", anchor)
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

// scanDirectEnvReads 用 AST 扫描 backend 模块内非测试 Go 文件中直接读取环境变量的
// 字面量调用。支持的调用形态：
//   - os.Getenv("NAME") / os.LookupEnv("NAME") → 须进 docs 与 .env.example；
//   - envOr("NAME", ...)（cmd/seed 的辅助函数）→ 只要求进 docs
//     （这些变量在 .env 加载之前读取、只能从 shell 导出）。
//
// 新增其他读取封装时需同步扩展本函数，否则新变量对测试不可见（锚点断言只覆盖
// 已知变量，不能替代这一点）。
func scanDirectEnvReads(t *testing.T, moduleRoot string) directEnvReads {
	t.Helper()
	res := directEnvReads{
		all:        make(map[string]bool),
		inTemplate: make(map[string]bool),
	}
	fset := token.NewFileSet()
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
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("解析 %s: %w", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				pkg, ok := fun.X.(*ast.Ident)
				if !ok || pkg.Name != "os" || (fun.Sel.Name != "Getenv" && fun.Sel.Name != "LookupEnv") {
					return true
				}
				if name, ok := callStringArg(call, 0); ok {
					res.all[name] = true
					res.inTemplate[name] = true
				}
			case *ast.Ident:
				if fun.Name != "envOr" {
					return true
				}
				if name, ok := callStringArg(call, 0); ok {
					res.all[name] = true
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 %s 下直接读取的环境变量: %v", moduleRoot, err)
	}
	return res
}

// callStringArg 取调用第 i 个参数；仅接受字符串字面量。
func callStringArg(call *ast.CallExpr, i int) (string, bool) {
	if len(call.Args) <= i {
		return "", false
	}
	lit, ok := call.Args[i].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return s, true
}

// parseDocTableEnvs 只解析 docs/env-vars.md 的 Markdown 表格：
//   - 首列认反引号包裹的 `NAME` 与 `NAME=value`（变量必须在此出现才算文档化）；
//   - 其他列只认 `NAME=value`（裸大写词可能是 `TLS` 这类术语，避免误判为废弃变量）；
//   - 正文散文不参与。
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
		t.Skipf("未找到 %s 且仓库根无 .git（独立 module 检出）：跳过 docs 比对，本次覆盖降为仅 backend/.env.example", docsPath)
	}

	nameOrAssign := regexp.MustCompile("`([A-Z][A-Z0-9_]*)(?:=[^`]*)?`")
	assignOnly := regexp.MustCompile("`([A-Z][A-Z0-9_]*)=")
	envs := make(map[string]bool)
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 3 {
			continue // 需要至少「首列 + 一个内容列」
		}
		for _, m := range nameOrAssign.FindAllStringSubmatch(cells[1], -1) {
			envs[m[1]] = true
		}
		for _, cell := range cells[2:] {
			for _, m := range assignOnly.FindAllStringSubmatch(cell, -1) {
				envs[m[1]] = true
			}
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
		t.Errorf("%s 缺少代码在用的环境变量（文档需出现在表格首列，模板需为 NAME= 行）：%v", surface, missing)
	}
	if len(stale) > 0 {
		t.Errorf("%s 中的环境变量代码已不再使用（删除或核对拼写）：%v", surface, stale)
	}
}

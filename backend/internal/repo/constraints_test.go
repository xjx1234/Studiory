package repo

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	bunModule     = "github.com/uptrace/bun"
	bunMigratePkg = bunModule + "/migrate"
)

// 按编译时的真实包路径校验分层，改名工具无需替换测试中的字符串。
var (
	backendRepoPkg = reflect.TypeFor[Storage]().PkgPath()
	factoryPkg     = backendRepoPkg + "/factory"
	infraStorePkg  = strings.TrimSuffix(backendRepoPkg, "/repo") + "/store"
)

// TestImportLayering 固化 Step 1 的依赖约束：
//   - bun 只允许出现在 internal/repo 层，迁移继续用 golang-migrate；
//   - 业务装配只能经 internal/repo/factory 选择具体实现，
//     service/http/app/cmd 不得直接引用 pg、mysql 等子包；
//   - factory 只允许组合根（internal/app、cmd）与 factory 自身引用；
//   - service/http 不得直接依赖连接层 internal/store。
func TestImportLayering(t *testing.T) {
	moduleRoot := filepath.Join("..", "..") // backend
	fset := token.NewFileSet()
	seenApp := false
	seenFactoryImport := false
	scanned := 0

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

		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		rel, err := filepath.Rel(moduleRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		scanned++
		if rel == "internal/app/app.go" {
			seenApp = true
		}

		for _, spec := range file.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("%s: unquote import %s: %w", rel, spec.Path.Value, err)
			}
			if msg := importViolation(rel, imp); msg != "" {
				t.Errorf("%s: import %q: %s", rel, imp, msg)
			}
			if imp == factoryPkg {
				seenFactoryImport = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 backend 失败: %v", err)
	}

	// 锚点：扫描范围或装配入口一旦移动，测试必须显式失败，不能静默通过。
	if scanned < 50 || !seenApp {
		t.Fatalf("扫描异常：%d 个非测试 Go 文件，app.go 可见=%v；请更新扫描根目录", scanned, seenApp)
	}
	if !seenFactoryImport {
		t.Fatalf("未发现 %s 的引用；装配入口若已移动，请同步更新本约束", factoryPkg)
	}
}

func TestImportViolationRules(t *testing.T) {
	tests := []struct {
		name string
		file string
		imp  string
		want bool
	}{
		{name: "业务装配使用 factory", file: "internal/app/app.go", imp: factoryPkg},
		{name: "cmd 使用 factory", file: "cmd/seed/main.go", imp: factoryPkg},
		{name: "业务只依赖 repo 根包", file: "internal/service/user/service.go", imp: backendRepoPkg},
		{name: "service 直连 factory", file: "internal/service/user/service.go", imp: factoryPkg, want: true},
		{name: "http 直连 factory", file: "internal/http/user.go", imp: factoryPkg, want: true},
		{name: "service 直连 bunstore", file: "internal/service/user/service.go", imp: backendRepoPkg + "/bunstore", want: true},
		{name: "cmd 绕过 factory 使用 conformance", file: "cmd/seed/main.go", imp: backendRepoPkg + "/conformance", want: true},
		{name: "app 可使用连接层", file: "internal/app/app.go", imp: infraStorePkg},
		{name: "cmd 可使用连接层", file: "cmd/seed/main.go", imp: infraStorePkg},
		{name: "service 直连连接层", file: "internal/service/user/service.go", imp: infraStorePkg, want: true},
		{name: "http 直连连接层", file: "internal/http/router.go", imp: infraStorePkg, want: true},
		{name: "repo 内部使用 bun", file: "internal/repo/bunstore/store.go", imp: bunModule + "/dialect/pgdialect"},
		{name: "service 使用 bun", file: "internal/service/user/service.go", imp: bunModule, want: true},
		{name: "repo 内部使用 bun/migrate", file: "internal/repo/factory/factory.go", imp: bunMigratePkg, want: true},
		{name: "迁移工具使用 bun/migrate", file: "cmd/migrate/main.go", imp: bunMigratePkg, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := importViolation(tt.file, tt.imp) != ""; got != tt.want {
				t.Fatalf("importViolation(%q, %q) violated=%v, want %v", tt.file, tt.imp, got, tt.want)
			}
		})
	}
}

func importViolation(relFile, imp string) string {
	switch {
	case imp == bunMigratePkg || strings.HasPrefix(imp, bunMigratePkg+"/"):
		return "迁移仍由 golang-migrate 执行，禁止引入 bun/migrate"
	case (imp == bunModule || strings.HasPrefix(imp, bunModule+"/")) && !underDir(relFile, "internal/repo"):
		return "bun 只允许出现在 internal/repo 层"
	case imp == factoryPkg && !mayImportFactory(relFile):
		return "factory 只允许组合根（internal/app、cmd）与 factory 自身引用"
	case imp == infraStorePkg && (underDir(relFile, "internal/service") || underDir(relFile, "internal/http")):
		return "service/http 不得直接依赖连接层 internal/store"
	case strings.HasPrefix(imp, backendRepoPkg+"/") &&
		!underDir(relFile, "internal/repo") &&
		imp != factoryPkg:
		return "repo 子包只允许经 internal/repo/factory 装配"
	}
	return ""
}

func mayImportFactory(relFile string) bool {
	return underDir(relFile, "internal/app") ||
		underDir(relFile, "cmd") ||
		underDir(relFile, "internal/repo/factory")
}

func underDir(relFile, dir string) bool {
	rel := filepath.ToSlash(relFile)
	return rel == dir || strings.HasPrefix(rel, dir+"/")
}

// TestStorageContractIsFrozen 锁定 repo.Storage 的方法集。service/http 只依赖这个
// 契约；方法增删必须是有意识的决定，并同步本测试与各实现。
func TestStorageContractIsFrozen(t *testing.T) {
	typ := reflect.TypeOf((*Storage)(nil)).Elem()
	methods := make([]string, 0, typ.NumMethod())
	for i := 0; i < typ.NumMethod(); i++ {
		methods = append(methods, typ.Method(i).Name)
	}
	sort.Strings(methods)

	want := []string{
		"Audit", "Close", "OAuth", "PendingRevocations", "Ping", "Todos", "Users",
		"WithUserAuditTx", "WithUserOAuthTx", "WithUserRevocationTx",
		// scaffold:storage-methods
	}
	sort.Strings(want)
	if !slices.Equal(methods, want) {
		t.Fatalf("repo.Storage 方法集变化：got %v, want %v；如需调整契约，请先确认 service/http 不受影响", methods, want)
	}
}

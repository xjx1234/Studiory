package scaffold

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestNewModuleScaffold 在仓库的临时副本上使用专用模块名，避免与 README 示例 order 冲突：
// 验证脚本能生成完整竖切片并自检通过（gofmt/build/go test/vet），
// 同时验证非法名称与重复生成会响亮失败且不改动任何文件。
func TestNewModuleScaffold(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	// backend/internal/scaffold → 仓库根目录
	root = filepath.Clean(filepath.Join(root, "..", "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "scripts", "new-module.sh")); err != nil {
		t.Fatalf("locate repo root %s: %v", root, err)
	}

	dst := t.TempDir()
	for _, name := range []string{"backend", "docs", "scripts"} {
		if err := os.CopyFS(filepath.Join(dst, name), os.DirFS(filepath.Join(root, name))); err != nil {
			t.Fatalf("copy %s: %v", name, err)
		}
	}
	for _, name := range []string{"Makefile"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	runMake := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("make", append([]string{"-C", dst}, args...)...)
		cmd.Env = withoutEnv(os.Environ(), "MAKEFLAGS", "MFLAGS")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	before := snapshotTree(t, dst)

	invalid := []struct {
		name string
		args []string
	}{
		{"missing name", []string{"new-module"}},
		{"empty name", []string{"new-module", "NAME="}},
		{"uppercase", []string{"new-module", "NAME=Order"}},
		{"hyphen", []string{"new-module", "NAME=order-item"}},
		{"digit prefix", []string{"new-module", "NAME=1order"}},
		{"reserved user", []string{"new-module", "NAME=user"}},
		{"reserved todo", []string{"new-module", "NAME=todo"}},
		{"reserved auth", []string{"new-module", "NAME=auth"}},
		{"reserved admin", []string{"new-module", "NAME=admin"}},
		{"go keyword type", []string{"new-module", "NAME=type"}},
		{"go keyword func", []string{"new-module", "NAME=func"}},
		{"existing singular table", []string{"new-module", "NAME=todos"}},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			out, err := runMake(t, tc.args...)
			if err == nil {
				t.Fatalf("expected failure, got success:\n%s", out)
			}
			if strings.TrimSpace(out) == "" {
				t.Fatal("expected an error message on stdout/stderr")
			}
			if after := snapshotTree(t, dst); !reflect.DeepEqual(after, before) {
				t.Fatal("invalid NAME modified the repository copy")
			}
		})
	}

	// 服务、测试装配和 OpenAPI 的标记均须唯一；验证最后一步失败时也没写盘。
	for _, tc := range []struct{ file, marker string }{
		{"backend/internal/app/app.go", "// scaffold:services"},
		{"backend/internal/repo/conformance/env.go", "// scaffold:conformance-suites"},
		{"backend/internal/repo/conformance/mysqlharness/conformance_test.go", "// scaffold:conformance"},
		{"docs/api/openapi.yaml", "# scaffold:paths"},
	} {
		path := filepath.Join(dst, tc.file)
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, count := range []int{0, 2} {
			broken := strings.Replace(string(original), tc.marker, strings.Repeat(tc.marker+"\n", count), 1)
			if err := os.WriteFile(path, []byte(broken), 0o644); err != nil {
				t.Fatal(err)
			}
			before := snapshotTree(t, dst)
			out, err := runMake(t, "new-module", "NAME=scaffoldprobe")
			if err == nil || !strings.Contains(out, tc.marker) || !reflect.DeepEqual(snapshotTree(t, dst), before) {
				t.Fatalf("%s count %d: expected preflight failure without writes: %v\n%s", tc.marker, count, err, out)
			}
		}
		if err := os.WriteFile(path, original, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 下游允许重命名示例类型、调整用例名称和注释；不能再靠这些文本定位。
	for _, rel := range []string{"http/module.go", "http/openapi_schema_test.go", "repo/conformance/env.go"} {
		path := filepath.Join(dst, "backend", "internal", rel)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		renamed := strings.NewReplacer("adminPingData", "customPingData", "admin ping", "custom ping", "// RunAudit 执行", "// RunAudit 运行", "DELETE FROM users", "delete from users").Replace(string(data))
		if err := os.WriteFile(path, []byte(renamed), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	out, err := runMake(t, "new-module", "NAME=scaffoldprobe")
	if err != nil {
		t.Fatalf("make new-module NAME=scaffoldprobe failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "OK: 模块 scaffoldprobe 已生成并通过自检") {
		t.Fatalf("unexpected output:\n%s", out)
	}

	backend := filepath.Join(dst, "backend")
	for _, rel := range []string{
		"internal/repo/scaffoldprobe_repo.go",
		"internal/repo/bunstore/scaffoldprobe_repo_test.go",
		"internal/repo/bunstore/scaffoldprobe_repo.go",
		"internal/service/scaffoldprobe/service.go",
		"internal/service/scaffoldprobe/service_test.go",
		"internal/http/user_scaffoldprobe.go",
		"internal/http/user_scaffoldprobe_test.go",
		"internal/repo/conformance/scaffoldprobes.go",
		"e2e/scaffoldprobe_test.go",
	} {
		if _, err := os.Stat(filepath.Join(backend, rel)); err != nil {
			t.Errorf("expected generated file %s: %v", rel, err)
		}
	}

	// 迁移序号由现有最大前缀推导，这里按模式匹配，避免在测试里硬编码下一个序号。
	for _, dir := range []string{"migrations", filepath.Join("migrations", "mysql")} {
		for _, suffix := range []string{".up.sql", ".down.sql"} {
			matches, err := filepath.Glob(filepath.Join(backend, dir, "[0-9][0-9][0-9][0-9][0-9][0-9]_scaffoldprobes"+suffix))
			if err != nil {
				t.Fatalf("glob %s: %v", dir, err)
			}
			if len(matches) != 1 {
				t.Fatalf("%s: expected exactly 1 scaffoldprobes%s migration, got %v", dir, suffix, matches)
			}
			if suffix == ".up.sql" {
				ddl, err := os.ReadFile(matches[0])
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(ddl), "(user_id, created_at DESC, id DESC)") {
					t.Errorf("missing owner cursor index in %s", matches[0])
				}
			}
		}
	}

	openapiBytes, err := os.ReadFile(filepath.Join(dst, "docs", "api", "openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi.yaml: %v", err)
	}
	openapi := string(openapiBytes)
	for _, want := range []string{
		"    ScaffoldprobeItem:",
		"  /api/v1/user/scaffoldprobes:",
		"  /api/v1/user/scaffoldprobes/cursor:",
		"    ScaffoldprobeCursorData:",
		"  /api/v1/user/scaffoldprobes/{id}:",
	} {
		if !strings.Contains(openapi, want) {
			t.Errorf("openapi.yaml missing %q", want)
		}
	}

	storeGo, err := os.ReadFile(filepath.Join(backend, "internal", "repo", "store.go"))
	if err != nil {
		t.Fatalf("read store.go: %v", err)
	}
	if !strings.Contains(string(storeGo), "Scaffoldprobes() ScaffoldprobeRepo") {
		t.Error("repo.Storage missing Scaffoldprobes() ScaffoldprobeRepo")
	}
	moduleGo, err := os.ReadFile(filepath.Join(backend, "internal", "http", "module.go"))
	if err != nil {
		t.Fatalf("read module.go: %v", err)
	}
	if !strings.Contains(string(moduleGo), "type ScaffoldprobeModule struct") {
		t.Error("module.go missing ScaffoldprobeModule")
	}

	afterFirst := snapshotTree(t, dst)

	// 同一名称再次生成必须在预检阶段失败，且不产生任何文件改动。
	out, err = runMake(t, "new-module", "NAME=scaffoldprobe")
	if err == nil {
		t.Fatalf("second generation should fail, got success:\n%s", out)
	}
	if !strings.Contains(out, "ERROR:") {
		t.Errorf("expected explicit ERROR message, got:\n%s", out)
	}
	if afterSecond := snapshotTree(t, dst); !reflect.DeepEqual(afterSecond, afterFirst) {
		t.Fatal("failed second generation modified the repository copy")
	}

	// 首次插入和 gofmt 后标记仍应可用；第二个模块必须与第一个同时编译并通过契约测试。
	if out, err := runMake(t, "new-module", "NAME=scaffoldextra"); err != nil {
		t.Fatalf("generate another module: %v\n%s", err, out)
	}
}

func withoutEnv(env []string, keys ...string) []string {
	drop := make(map[string]bool, len(keys))
	for _, k := range keys {
		drop[k] = true
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if !drop[key] {
			out = append(out, kv)
		}
	}
	return out
}

func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		snap[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return snap
}

package config

import (
	"os"
	"regexp"
	"sort"
	"testing"
)

// bootstrapEnvs 是不经 viper bindings、由启动代码直接读取的引导型变量。
var bootstrapEnvs = []string{"CONFIG_PATH"}

// TestEnvVarsDocumented 防的是 N-11 那类漂移：代码里加了环境变量，文档/模板没跟上
// （DB_DRIVER 曾长期缺席 env-vars.md 与 .env.example）。按集合双向比对：
// 代码在用但文档没写（漏写）、文档写了但代码已删（过期）都会失败。
func TestEnvVarsDocumented(t *testing.T) {
	codeEnvs := make(map[string]bool, len(envBindings)+len(bootstrapEnvs))
	for _, env := range envBindings {
		codeEnvs[env] = true
	}
	for _, env := range bootstrapEnvs {
		codeEnvs[env] = true
	}

	sources := []struct {
		name    string
		path    string
		pattern *regexp.Regexp
	}{
		// docs/env-vars.md：变量名以反引号整段包裹（表格与正文一致）。
		{"docs/env-vars.md", "../../../docs/env-vars.md", regexp.MustCompile("`([A-Z][A-Z0-9_]*)`")},
		// backend/.env.example：行首（允许 `# ` 注释前缀）的 NAME= 形式。
		{"backend/.env.example", "../../.env.example", regexp.MustCompile(`(?m)^\s*#?\s*([A-Z][A-Z0-9_]*)\s*=`)},
	}

	for _, src := range sources {
		t.Run(src.name, func(t *testing.T) {
			raw, err := os.ReadFile(src.path)
			if err != nil {
				t.Fatalf("read %s: %v", src.path, err)
			}
			documented := make(map[string]bool)
			for _, m := range src.pattern.FindAllStringSubmatch(string(raw), -1) {
				documented[m[1]] = true
			}

			var missing, stale []string
			for env := range codeEnvs {
				if !documented[env] {
					missing = append(missing, env)
				}
			}
			for env := range documented {
				if !codeEnvs[env] {
					stale = append(stale, env)
				}
			}
			sort.Strings(missing)
			sort.Strings(stale)
			if len(missing) > 0 {
				t.Errorf("代码在用的环境变量未文档化（补进 %s）：%v", src.name, missing)
			}
			if len(stale) > 0 {
				t.Errorf("%s 中的环境变量代码已不再使用（删除或核对拼写）：%v", src.name, stale)
			}
		})
	}
}

//go:build ignore

// 由 rename-module.sh 直接 go run。只改 import 字面量，不改注释或本地文件路径。
package main

import (
	"bytes"
	"go/parser"
	"go/token"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: go run rename-imports.go <old-module> <new-module>")
	}
	old, next := os.Args[1], os.Args[2]
	// 扫描所有构建标签（含 integration），解析成功后再写文件。
	changes := make(map[string][]byte)
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == "vendor" || entry.Name() == ".git") {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, parser.ImportsOnly)
		if err != nil {
			return err
		}
		var out bytes.Buffer
		last := 0
		for _, imp := range file.Imports {
			pkg, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			suffix, ok := strings.CutPrefix(pkg, old+"/")
			if !ok {
				continue
			}
			out.Write(src[last:fset.PositionFor(imp.Path.Pos(), false).Offset])
			out.WriteString(strconv.Quote(next + "/" + suffix))
			last = fset.PositionFor(imp.Path.End(), false).Offset
		}
		if last != 0 {
			out.Write(src[last:])
			changes[path] = out.Bytes()
		}
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
	for path, src := range changes {
		if err := os.WriteFile(path, src, 0o600); err != nil {
			log.Fatal(err)
		}
	}
}

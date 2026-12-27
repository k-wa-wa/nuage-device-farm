package internal_test

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const modulePrefix = "github.com/k-wa-wa/nuage-device-farm/"

type listedPackage struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	Imports    []string
}

func listModulePackages(t *testing.T) []listedPackage {
	t.Helper()
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = ".."
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -json ./... failed: %v", err)
	}

	var pkgs []listedPackage
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p listedPackage
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode go list json failed: %v", err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

func isStdlib(imp string) bool {
	if !strings.Contains(imp, "/") {
		return !strings.Contains(imp, ".")
	}
	first := strings.SplitN(imp, "/", 2)[0]
	return !strings.Contains(first, ".")
}

func TestArchitectureDependencies(t *testing.T) {
	pkgs := listModulePackages(t)

	for _, p := range pkgs {
		rel := strings.TrimPrefix(p.ImportPath, modulePrefix)
		isSubpkg := func(prefix string) bool {
			return rel == prefix || strings.HasPrefix(rel, prefix+"/")
		}

		switch {
		case isSubpkg("internal/domain"):
			for _, imp := range p.Imports {
				if strings.HasPrefix(imp, modulePrefix+"internal/") {
					t.Errorf("domain (%s) must not import internal packages, found %s", rel, imp)
				}
				if !isStdlib(imp) {
					t.Errorf("domain (%s) must only import stdlib, found %s", rel, imp)
				}
			}
			fset := token.NewFileSet()
			for _, gf := range p.GoFiles {
				fileAst, err := parser.ParseFile(fset, filepath.Join(p.Dir, gf), nil, 0)
				if err != nil {
					t.Fatalf("parse %s failed: %v", gf, err)
				}
				ast.Inspect(fileAst, func(n ast.Node) bool {
					st, ok := n.(*ast.StructType)
					if !ok || st.Fields == nil {
						return true
					}
					for _, f := range st.Fields.List {
						if f.Tag == nil {
							continue
						}
						tagVal := strings.Trim(f.Tag.Value, "`")
						tag := reflect.StructTag(tagVal)
						if _, hasJSON := tag.Lookup("json"); hasJSON {
							t.Errorf("domain struct in %s must not have json tags: %s", gf, f.Tag.Value)
						}
						if _, hasDB := tag.Lookup("db"); hasDB {
							t.Errorf("domain struct in %s must not have db tags: %s", gf, f.Tag.Value)
						}
					}
					return true
				})
			}

		case isSubpkg("internal/usecase"):
			// 許可リスト方式: 標準ライブラリと internal/domain のみ許可する
			for _, imp := range p.Imports {
				if imp == modulePrefix+"internal/domain" || strings.HasPrefix(imp, modulePrefix+"internal/domain/") {
					continue
				}
				if !isStdlib(imp) {
					t.Errorf("usecase (%s) must only import stdlib and internal/domain, found %s", rel, imp)
				}
			}

		case isSubpkg("internal/adapter"):
			for _, imp := range p.Imports {
				if strings.HasPrefix(imp, modulePrefix+"internal/infra") {
					t.Errorf("adapter (%s) must not import infra (%s)", rel, imp)
				}
				if imp == "database/sql" || strings.HasPrefix(imp, "github.com/jackc/pgx/v5") {
					t.Errorf("adapter (%s) must not import db driver (%s)", rel, imp)
				}
			}

		case isSubpkg("internal/infra"):
			for _, imp := range p.Imports {
				if strings.HasPrefix(imp, modulePrefix+"internal/adapter") {
					t.Errorf("infra (%s) must not import adapter (%s)", rel, imp)
				}
			}

		case isSubpkg("internal/config"):
			for _, imp := range p.Imports {
				if strings.HasPrefix(imp, modulePrefix+"internal/") &&
					imp != modulePrefix+"internal/domain" {
					t.Errorf("config (%s) must only import internal/domain among internal packages, found %s", rel, imp)
				}
			}

		case isSubpkg("internal/cli"):
			// CLI はサーバーと別系統のクライアント実装

		case rel == "internal":
			if len(p.GoFiles) > 0 {
				t.Errorf("internal root package must not contain non-test Go files: %v", p.GoFiles)
			}

		case isSubpkg("cmd"), isSubpkg("migrations"), isSubpkg("e2e"):
			// cmd は配線層、migrations は SQL 埋め込み、e2e は通しテスト
		default:
			t.Errorf("unexpected package outside standard layers: %s", rel)
		}
	}
}

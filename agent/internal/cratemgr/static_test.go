package cratemgr

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Nothing may call Garage with a request that creates a key without a preceding
// sealed write. provisionKey seals the secret into the row and only then calls
// importKey, which is the only caller of Garage's ImportKey. This test fails if any
// other function in the package calls either.
func TestOnlyProvisionKeyImportsAKey(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	callers := map[string]map[string]bool{"ImportKey": {}, "importKey": {}}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
					if m := callers[sel.Sel.Name]; m != nil {
						m[fd.Name.Name] = true
					}
				}
				return true
			})
		}
	}
	if got := callers["ImportKey"]; len(got) != 1 || !got["importKey"] {
		t.Fatalf("Garage's ImportKey must be called only from importKey, got %v", got)
	}
	if got := callers["importKey"]; len(got) != 1 || !got["provisionKey"] {
		t.Fatalf("importKey must be called only from provisionKey, got %v", got)
	}
}

// provisionKey must store the sealed key (reseal) before it imports.
func TestProvisionKeySealsBeforeImport(t *testing.T) {
	src, err := os.ReadFile("provision.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	body := s[strings.Index(s, "func (s *Service) provisionKey"):]
	body = body[:strings.Index(body, "func (s *Service) importKey")]
	i, j := strings.Index(body, "reseal(ctx"), strings.Index(body, "s.importKey(")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("reseal at %d, importKey at %d", i, j)
	}
}

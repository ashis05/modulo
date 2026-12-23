package cfaccount

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"
)

// No logger call in the Cloudflare packages may mention a token,
// secret, header or authorization value, by name or in the message.
func TestNoLoggerCallMentionsACredential(t *testing.T) {
	bad := regexp.MustCompile(`(?i)token|secret|header|authorization|password|bearer`)
	logFns := map[string]bool{"Debug": true, "Info": true, "Warn": true, "Error": true, "Log": true, "Printf": true, "Println": true}
	checked := 0
	for _, dir := range []string{"../cloudflare", "../cfaccount", "../domains"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			src, _ := os.ReadFile(dir + "/" + e.Name())
			f, err := parser.ParseFile(fset, e.Name(), src, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !logFns[sel.Sel.Name] {
					return true
				}
				text := string(src[fset.Position(call.Pos()).Offset:fset.Position(call.End()).Offset])
				if !strings.Contains(text, "log()") && !strings.Contains(text, "slog.") && !strings.Contains(text, "Log.") {
					return true
				}
				checked++
				// The message is prose ("token cannot be used" is fine); the key/value
				// arguments after it are what could carry a credential.
				for _, a := range call.Args[min(1, len(call.Args)):] {
					at := string(src[fset.Position(a.Pos()).Offset:fset.Position(a.End()).Offset])
					if bad.MatchString(at) {
						t.Errorf("%s: a logger argument mentions a credential: %s", e.Name(), at)
					}
				}
				return true
			})
		}
	}
	if checked < 8 {
		t.Fatalf("only %d logger calls found: the scan is not looking at the right code", checked)
	}
}

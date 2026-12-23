package dbbrowser

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbq"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

func TestLimiterOnePerDatabaseThreeInAll(t *testing.T) {
	l := newLimiter(3, 150*time.Millisecond)
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ctx := context.Background()
	r1, ok := l.acquire(ctx, a)
	if !ok {
		t.Fatal("first")
	}
	if _, ok := l.acquire(ctx, a); ok {
		t.Fatal("a second helper on the same database must wait and then give up")
	}
	r2, ok2 := l.acquire(ctx, b)
	r3, ok3 := l.acquire(ctx, c)
	if !ok2 || !ok3 {
		t.Fatal("different databases run side by side")
	}
	start := time.Now()
	if _, ok := l.acquire(ctx, d); ok || time.Since(start) < 100*time.Millisecond {
		t.Fatal("a fourth helper must wait and be refused")
	}
	r1()
	r4, ok := l.acquire(ctx, d)
	if !ok {
		t.Fatal("a slot was freed")
	}
	r2()
	r3()
	r4()
	// a refused attempt must not leak the per-database slot
	if r, ok := l.acquire(ctx, a); !ok {
		t.Fatal("slot leaked")
	} else {
		r()
	}
}

func TestLimiterConcurrentNeverExceedsThree(t *testing.T) {
	l := newLimiter(3, time.Second)
	var mu sync.Mutex
	cur, peak := 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, ok := l.acquire(context.Background(), uuid.New())
			if !ok {
				return
			}
			mu.Lock()
			cur++
			peak = max(peak, cur)
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			cur--
			mu.Unlock()
			rel()
		}()
	}
	wg.Wait()
	if peak > 3 {
		t.Fatalf("peak %d", peak)
	}
}

func TestParseHelper(t *testing.T) {
	good := `{"t":"head","columns":[{"name":"a","type":"int4"}]}
{"t":"row","cells":[{"v":"1"}]}
{"t":"foot","row_count":1,"command":"SELECT 1","ms":7}
`
	oc := parseHelper([]byte(good), 0, codeInternal)
	if oc.status != "done" || oc.rows != 1 || oc.ms != 7 || oc.body == nil || len(oc.body.Rows) != 1 {
		t.Fatalf("%+v", oc)
	}
	sqlErr := `{"t":"err","code":"sqlstate:42P01","error":{"sqlstate":"42P01","message":"relation \"x\" does not exist"}}` + "\n"
	oc = parseHelper([]byte(sqlErr), 0, codeInternal)
	if oc.status != "failed" || oc.code != "sqlstate:42P01" || oc.body.Error.Message == "" {
		t.Fatalf("%+v", oc)
	}
	// a code with free text is never stored
	evil := `{"t":"err","code":"password is hunter2: bad","error":{"message":"x"}}` + "\n"
	if oc := parseHelper([]byte(evil), 0, codeInternal); oc.code != codeInternal {
		t.Fatalf("code %q", oc.code)
	}
	// no last line: a write is "interrupted", never retried
	cut := `{"t":"head","columns":[]}` + "\n" + `{"t":"row","cel`
	if oc := parseHelper([]byte(cut), 2, contracts.DbErrInterrupted); oc.status != "failed" || oc.code != contracts.DbErrInterrupted {
		t.Fatalf("%+v", oc)
	}
	if oc := parseHelper(nil, 0, codeInternal); oc.status != "failed" {
		t.Fatalf("%+v", oc)
	}
	if oc := parseHelper([]byte(`{"t":"err","code":"refused","error":{"message":"m"}}`+"\n"), 0, codeInternal); oc.status != "refused" {
		t.Fatalf("%+v", oc)
	}
}

func TestHelperSpecIsHardened(t *testing.T) {
	spec := helperSpec("example/modulo-dbq@sha256:"+strings.Repeat("a", 64), dbRequestFor(uuid.New(), uuid.New()))
	if p := dockerx.HelperHardeningProblems(spec); len(p) != 0 {
		t.Fatalf("%v", p)
	}
	if len(spec.Env) != 0 || len(spec.Mounts) != 0 {
		t.Fatal("the helper gets no env and no mounts")
	}
	if spec.LogConfig.Type != "none" {
		t.Fatalf("log driver %q: the helper prints row data, so no log may be kept", spec.LogConfig.Type)
	}
}

// Static check: no logger call in this package takes an error, SQL,
// parameters or row data. Log lines carry ids, the op, counts and fixed codes.
func TestLoggerCallsNeverTakeErrorsOrSQL(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	banned := map[string]bool{"err": true, "sql": true, "SQL": true, "in": true, "params": true, "stdout": true, "body": true, "pw": true, "stdin": true}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f)
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Debug", "Info", "Warn", "Error", "Log", "Printf", "Println":
			default:
				return true
			}
			// only logger-looking receivers
			recv := exprString(sel.X)
			if !strings.Contains(recv, "Log") && recv != "log" && recv != "fmt" {
				return true
			}
			for _, a := range call.Args {
				ast.Inspect(a, func(m ast.Node) bool {
					if id, ok := m.(*ast.Ident); ok && banned[id.Name] {
						t.Errorf("%s: logger call passes %q", fset.Position(id.Pos()), id.Name)
					}
					if s, ok := m.(*ast.SelectorExpr); ok && (s.Sel.Name == "SQL" || s.Sel.Name == "Error" && exprString(s.X) != "") && strings.HasSuffix(exprString(s.X), "err") {
						t.Errorf("%s: logger call passes error text", fset.Position(s.Pos()))
					}
					return true
				})
			}
			return true
		})
	}
}

func exprString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return exprString(v.X) + "." + v.Sel.Name
	}
	return ""
}

func dbRequestFor(project, id uuid.UUID) db.DbRequest {
	return db.DbRequest{ID: id, ProjectID: project}
}

func TestStaleHelperIsExplained(t *testing.T) {
	batch := contracts.DbRequestInput{Batch: []contracts.DbBatchStmt{{SQL: "x"}}}
	stale := func() outcome {
		return outcome{status: "failed", code: contracts.DbErrBadRequest,
			body: &contracts.DbResultBody{Error: &contracts.DbError{Message: dbq.DecodeProblem}}}
	}
	got := explainStaleHelper(batch, stale())
	if got.body.Error.Message != staleHelperMsg || !strings.Contains(got.body.Error.Message, "DBQ_IMAGE") {
		t.Fatalf("a batch refused by an old helper is not explained: %q", got.body.Error.Message)
	}
	if got := explainStaleHelper(contracts.DbRequestInput{}, stale()); got.body.Error.Message != dbq.DecodeProblem {
		t.Fatal("a non-batch request must keep the helper's own message")
	}
	other := stale()
	other.body.Error.Message = "statement 1: bad expected row count"
	if got := explainStaleHelper(batch, other); got.body.Error.Message != other.body.Error.Message {
		t.Fatal("another bad_request must not be rewritten")
	}
}

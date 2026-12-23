package dbq

import (
	"errors"
	"fmt"
	"strings"
)

// MaxStatements is the most statements one console run may hold.
const MaxStatements = 50

// Split cuts sql into statements at top-level semicolons, with the same lexer
// as Classify (quotes, E” strings, dollar quotes, nested comments, parentheses).
// Empty pieces (";;", comments only) are dropped. When the text holds exactly one
// statement it is returned unchanged, so database error positions still point
// into the user's own text. A BEGIN ATOMIC function body cannot be cut safely
// here, so it is refused. The split only chooses what is sent; every piece goes
// to Postgres alone through the extended protocol, which refuses a piece that
// still holds two statements.
func Split(sql string) ([]string, error) {
	ts := lex(sql)
	for i := 0; i+1 < len(ts); i++ {
		if ts[i].kind == 'w' && ts[i].text == "BEGIN" && ts[i+1].kind == 'w' && ts[i+1].text == "ATOMIC" {
			return nil, errors.New("BEGIN ATOMIC function bodies are not supported in the console: write the body as a quoted string ($$ ... $$) or use a desktop client")
		}
	}
	var out []string
	first, last := -1, -1 // token indexes of the current piece
	flush := func() {
		if first >= 0 {
			out = append(out, sql[ts[first].start:ts[last].end])
		}
		first, last = -1, -1
	}
	for i, t := range ts {
		if t.kind == 'p' && t.text == ";" && t.depth == 0 {
			flush()
			continue
		}
		if first < 0 {
			first = i
		}
		last = i
	}
	flush()
	if len(out) > MaxStatements {
		return nil, fmt.Errorf("at most %d statements can run at once; this has %d", MaxStatements, len(out))
	}
	if len(out) == 1 {
		return []string{sql}, nil
	}
	return out, nil
}

// txControl are the verbs that start, end or park a transaction. A write run is
// one transaction of its own, so none of them may appear in it.
var txControl = map[string]bool{
	"BEGIN": true, "START": true, "COMMIT": true, "END": true, "ROLLBACK": true, "ABORT": true,
	"SAVEPOINT": true, "RELEASE": true,
}

// Refusal checks the statements of a run against the rules that need no
// database: COPY is never run here; a write run holds no transaction control;
// parameters belong to a single statement. It returns "" when the run may go on.
func Refusal(stmts []string, write bool, params int) string {
	if params > 0 && len(stmts) > 1 {
		return "parameters work with a single statement; remove them or run one statement"
	}
	for i, s := range stmts {
		c := Classify(s)
		if c.Verb == "COPY" {
			return "COPY is not supported here; use a desktop client for imports and exports"
		}
		if write && (txControl[c.Verb] || preparedTx(s, c)) {
			return fmt.Sprintf("statement %d: transaction control (%s) is not allowed: a write run is already one all-or-nothing transaction", i+1, strings.ToLower(c.Verb))
		}
	}
	return ""
}

// preparedTx spots PREPARE TRANSACTION (COMMIT PREPARED and ROLLBACK PREPARED
// start with a verb that is already in txControl).
func preparedTx(s string, c Class) bool {
	if c.Verb != "PREPARE" {
		return false
	}
	words := 0
	for _, t := range lex(s) {
		if t.kind == 'w' {
			words++
			if words == 2 {
				return t.text == "TRANSACTION"
			}
		}
	}
	return false
}

package dbq

import "strings"

// Class is what Classify learns about one SQL statement. It is a lexer-level
// check for the confirm dialog and for friendly refusals. SECURITY NEVER
// DEPENDS ON IT: the read-only transaction and the role's privileges are the
// barrier, and every attack test runs with the classifier switched off.
type Class struct {
	// Verb is the first keyword in upper case ("" for an empty statement).
	Verb string
	// Multi is true when something follows a top-level semicolon.
	Multi bool
	// Write is true for verbs that obviously change data or schema.
	Write bool
	// Destructive means the run needs the typed database name. It is false only
	// for INSERT, UPDATE/DELETE with a top-level WHERE, CREATE, COMMENT, ALTER
	// TABLE that only adds, and plain reads, and only when no bare delete,
	// update, merge, drop or truncate keyword hides inside them.
	Destructive bool
	// HasWhere is true when a WHERE keyword appears at parenthesis depth 0.
	HasWhere bool
}

var writeVerbs = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "TRUNCATE": true,
	"DROP": true, "ALTER": true, "CREATE": true, "GRANT": true, "REVOKE": true,
	"COPY": true, "VACUUM": true, "REINDEX": true, "CLUSTER": true, "REFRESH": true,
	"LOCK": true, "COMMENT": true, "DISCARD": true, "REASSIGN": true, "SECURITY": true,
	"IMPORT": true, "ANALYZE": true,
}

// tok is one lexical token. Comments and white space are dropped. Words and
// numbers are upper-cased; a string, quoted identifier or dollar quote is one
// token of kind 'q'; anything else is a one-byte 'p' token. depth is the
// parenthesis depth around the token (a "(" and its ")" share one depth).
type tok struct {
	kind       byte // 'w' word, 'q' quoted, 'n' number, 'p' punctuation
	text       string
	depth      int
	start, end int
}

// lex tokenises sql with the agent's lexer: strings, E” strings, quoted
// identifiers, dollar quotes, nested comments and parentheses.
func lex(sql string) []tok {
	var out []tok
	depth := 0
	i, n := 0, len(sql)
	add := func(kind byte, text string, d, start, end int) {
		out = append(out, tok{kind: kind, text: text, depth: d, start: start, end: end})
	}
	for i < n {
		ch := sql[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v':
			i++
		case ch == '-' && i+1 < n && sql[i+1] == '-':
			for i < n && sql[i] != '\n' && sql[i] != '\r' { // Postgres ends a line comment at either
				i++
			}
		case ch == '/' && i+1 < n && sql[i+1] == '*':
			i = skipBlockComment(sql, i)
		case ch == '\'':
			esc := i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i < 2 || !isWordByte(sql[i-2]))
			j := skipQuoted(sql, i, '\'', esc)
			add('q', "'", depth, i, j)
			i = j
		case ch == '"':
			j := skipQuoted(sql, i, '"', false)
			add('q', "\"", depth, i, j)
			i = j
		case ch == '$':
			if end, ok := skipDollar(sql, i); ok {
				add('q', "$", depth, i, end)
				i = end
			} else {
				add('p', "$", depth, i, i+1)
				i++
			}
		case ch == '(':
			add('p', "(", depth, i, i+1)
			depth++
			i++
		case ch == ')':
			if depth > 0 {
				depth--
			}
			add('p', ")", depth, i, i+1)
			i++
		case isWordStart(ch) || (ch >= '0' && ch <= '9'):
			j := i + 1
			for j < n && isWordByte(sql[j]) {
				j++
			}
			kind := byte('w')
			if ch >= '0' && ch <= '9' {
				kind = 'n'
			}
			add(kind, strings.ToUpper(sql[i:j]), depth, i, j)
			i = j
		default:
			add('p', string(ch), depth, i, i+1)
			i++
		}
	}
	return out
}

// Classify lexes one statement just far enough to find its first keyword,
// whether more statements follow, whether a top-level WHERE exists, and whether
// the console must ask for the typed database name.
func Classify(sql string) Class {
	return classifyToks(lex(sql))
}

func classifyToks(ts []tok) Class {
	var c Class
	sawSemi := false
	for _, t := range ts {
		if sawSemi && !(t.kind == 'p' && (t.text == ";" || t.text == ")")) {
			c.Multi = true
		}
		if t.kind == 'p' && t.text == ";" && t.depth == 0 {
			sawSemi = true
		}
		if t.kind == 'w' {
			if c.Verb == "" {
				c.Verb = t.text
			}
			if t.text == "WHERE" && t.depth == 0 {
				c.HasWhere = true
			}
		}
	}
	c.Write = writeVerbs[c.Verb]
	c.Destructive = c.Multi || needsTypedName(c, ts)
	return c
}

// readVerbs never change data by themselves.
var readVerbs = map[string]bool{
	"SELECT": true, "WITH": true, "VALUES": true, "TABLE": true, "SHOW": true, "EXPLAIN": true,
}

// removeWords make an otherwise exempt statement ask for the name.
var removeWords = map[string]bool{"DELETE": true, "UPDATE": true, "MERGE": true, "DROP": true, "TRUNCATE": true}

// needsTypedName is the confirm verdict for one statement: not a security
// barrier, an accident guard that errs toward asking.
func needsTypedName(c Class, ts []tok) bool {
	exempt := false
	switch {
	case c.Verb == "INSERT", c.Verb == "CREATE", c.Verb == "COMMENT", readVerbs[c.Verb]:
		exempt = true
	case c.Verb == "UPDATE" || c.Verb == "DELETE":
		exempt = c.HasWhere
	case c.Verb == "ALTER":
		exempt = alterOnlyAdds(ts)
	}
	if !exempt {
		return true
	}
	return hasBareRemoveWord(ts)
}

// hasBareRemoveWord looks, at any depth, for a delete, update, merge, drop or
// truncate keyword after the first word, except ON DELETE, ON UPDATE, DO UPDATE,
// FOR UPDATE and FOR NO KEY UPDATE. The exempting word must be the token right
// before (punctuation and quoted names count as tokens, comments do not).
func hasBareRemoveWord(ts []tok) bool {
	isWord := func(i int, w string) bool { return i >= 0 && ts[i].kind == 'w' && ts[i].text == w }
	first := true
	for i, t := range ts {
		if t.kind != 'w' {
			continue
		}
		if first {
			first = false
			continue
		}
		if !removeWords[t.text] {
			continue
		}
		ok := false
		switch t.text {
		case "DELETE":
			ok = isWord(i-1, "ON")
		case "UPDATE":
			ok = isWord(i-1, "ON") || isWord(i-1, "DO") || isWord(i-1, "FOR") ||
				(isWord(i-1, "KEY") && isWord(i-2, "NO") && isWord(i-3, "FOR"))
		}
		if !ok {
			return true
		}
	}
	return false
}

// alterOnlyAdds is true for ALTER TABLE [IF EXISTS] [ONLY] name [*] whose every
// comma-separated action starts with ADD.
func alterOnlyAdds(ts []tok) bool {
	i := 0
	for i < len(ts) && ts[i].kind != 'w' {
		i++
	}
	if i+1 >= len(ts) || ts[i].text != "ALTER" || ts[i+1].text != "TABLE" {
		return false
	}
	i += 2
	if i+1 < len(ts) && ts[i].text == "IF" && ts[i+1].text == "EXISTS" {
		i += 2
	}
	if i < len(ts) && ts[i].kind == 'w' && ts[i].text == "ONLY" {
		i++
	}
	if i >= len(ts) || (ts[i].kind != 'w' && ts[i].kind != 'q') {
		return false
	}
	i++
	for i+1 < len(ts) && ts[i].kind == 'p' && ts[i].text == "." && (ts[i+1].kind == 'w' || ts[i+1].kind == 'q') {
		i += 2
	}
	if i < len(ts) && ts[i].kind == 'p' && ts[i].text == "*" {
		i++
	}
	startOfAction := true
	actions := 0
	for ; i < len(ts); i++ {
		t := ts[i]
		if t.kind == 'p' && t.depth == 0 && t.text == ";" {
			break
		}
		if startOfAction {
			if t.kind != 'w' || t.text != "ADD" {
				return false
			}
			actions++
			startOfAction = false
			continue
		}
		if t.kind == 'p' && t.depth == 0 && t.text == "," {
			startOfAction = true
		}
	}
	return actions > 0 && !startOfAction
}

func isWordStart(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b >= 0x80
}

func isWordByte(b byte) bool { return isWordStart(b) || (b >= '0' && b <= '9') || b == '$' }

func skipBlockComment(s string, i int) int {
	depth := 0
	for i < len(s) {
		switch {
		case s[i] == '/' && i+1 < len(s) && s[i+1] == '*':
			depth++
			i += 2
		case s[i] == '*' && i+1 < len(s) && s[i+1] == '/':
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return i
}

// skipQuoted returns the index after the closing quote. A doubled quote is an
// escaped quote; in an E” string a backslash escapes the next byte.
func skipQuoted(s string, i int, q byte, backslash bool) int {
	i++
	for i < len(s) {
		switch {
		case backslash && s[i] == '\\':
			i += 2
		case s[i] == q:
			if i+1 < len(s) && s[i+1] == q {
				i += 2
				continue
			}
			return i + 1
		default:
			i++
		}
	}
	return len(s)
}

// skipDollar handles $tag$ ... $tag$. A "$1" parameter is not a dollar quote.
func skipDollar(s string, i int) (int, bool) {
	j := i + 1
	for j < len(s) && (s[j] == '_' || (s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') || (j > i+1 && s[j] >= '0' && s[j] <= '9') || s[j] >= 0x80) {
		j++
	}
	if j >= len(s) || s[j] != '$' {
		return 0, false
	}
	tag := s[i : j+1]
	if k := strings.Index(s[j+1:], tag); k >= 0 {
		return j + 1 + k + len(tag), true
	}
	return len(s), true
}

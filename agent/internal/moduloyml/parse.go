// Package moduloyml parses the optional modulo.yml file from a user's repository. The file is hostile input: the parser
// is strict, bounded and never follows aliases. It does no I/O except reading the reader it is given;
// Open (open.go) is the one safe way to get that reader from a checkout.
package moduloyml

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// FileName is the config file name. It is the only name read.
const FileName = "modulo.yml"

const (
	// MaxBytes is the largest accepted file.
	MaxBytes = 8 * 1024
	// MaxDatabases is the most entries under `databases`.
	MaxDatabases = 4
	maxDepth     = 4
	maxNodes     = 64
	maxScalar    = 128
	// maxLongScalar is the byte cap of a release or rollback command (1024 characters, 4 bytes each at most).
	maxLongScalar = 4096
	// MaxProblems caps the problems returned.
	MaxProblems = 10
	// SupportedVersion is the only schema version.
	SupportedVersion = 1
)

// Database kinds.
const (
	Postgres = "postgres"
	Redis    = "redis"
)

var (
	slugRe = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`)
	envRe  = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	intRe  = regexp.MustCompile(`^[0-9]{1,4}$`)

	reservedEnv = map[string]bool{
		"PORT": true, "HOSTNAME": true, "PATH": true, "HOME": true,
		"LD_PRELOAD": true, "LD_LIBRARY_PATH": true, "NODE_OPTIONS": true,
	}
)

// Offered lists the major versions Modulo offers per kind, and the default used
// when the config file omits a version. The caller fills it from the contracts.
type Offered struct {
	Postgres        []int
	Redis           []int
	DefaultPostgres int
	DefaultRedis    int
}

func (o Offered) majors(kind string) []int {
	if kind == Postgres {
		return o.Postgres
	}
	return o.Redis
}

func (o Offered) def(kind string) int {
	if kind == Postgres {
		return o.DefaultPostgres
	}
	return o.DefaultRedis
}

func (o Offered) has(kind string, v int) bool {
	for _, m := range o.majors(kind) {
		if m == v {
			return true
		}
	}
	return false
}

func (o Offered) list(kind string) string {
	s := make([]string, 0, len(o.majors(kind)))
	for _, m := range o.majors(kind) {
		s = append(s, strconv.Itoa(m))
	}
	return strings.Join(s, ", ")
}

// DB is one validated database request.
type DB struct {
	Name    string // slug, identity in the project
	Kind    string // Postgres or Redis
	Version int    // an offered major; the default when the file omitted it
	Env     string // variable name the URL is injected as
}

// Spec is a fully validated config file.
type Spec struct {
	Version   int
	Databases []DB
}

// Problem is one thing wrong with the file. Line is 0 when unknown.
type Problem struct {
	Line int
	Msg  string
	// File is the file name shown in messages; "" means FileName.
	File string
}

func (p Problem) String() string {
	name := p.File
	if name == "" {
		name = FileName
	}
	if p.Line > 0 {
		return fmt.Sprintf("%s: line %d: %s", name, p.Line, p.Msg)
	}
	return name + ": " + p.Msg
}

type collector struct {
	ps   []Problem
	name string // the file being parsed, for messages
}

func (c *collector) add(line int, format string, a ...any) {
	if len(c.ps) < MaxProblems {
		c.ps = append(c.ps, Problem{Line: line, Msg: fmt.Sprintf(format, a...), File: c.name})
	}
}

// show makes a hostile string safe and short to print.
func show(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= 40 {
			b.WriteString("...")
			break
		}
		if r == utf8.RuneError || !unicode.IsPrint(r) || r == '`' {
			r = '?'
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// Parse reads and validates a config file named FileName. See ParseNamed.
func Parse(r io.Reader, off Offered) (Spec, []Problem) {
	return ParseNamed(r, off, FileName)
}

// ParseNamed reads and validates a config file; name (FileName) is
// the file name used in every message. An empty (or
// comment-only) file is a valid Spec with no databases. When the returned
// problems are non-empty the Spec must not be used.
func ParseNamed(r io.Reader, off Offered, name string) (Spec, []Problem) {
	c := &collector{name: name}
	data, err := io.ReadAll(io.LimitReader(r, MaxBytes+1))
	if err != nil {
		c.add(0, "cannot read the file")
		return Spec{}, c.ps
	}
	if len(data) > MaxBytes {
		c.add(0, "file is larger than %d KiB", MaxBytes/1024)
		return Spec{}, c.ps
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		c.add(0, "file is not valid UTF-8 text")
		return Spec{}, c.ps
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return Spec{Version: SupportedVersion}, nil
		}
		line, msg := yamlErr(err)
		c.add(line, "%s", msg)
		return Spec{}, c.ps
	}
	var extra yaml.Node
	err = dec.Decode(&extra)
	switch {
	case err == nil:
		c.add(extra.Line, "more than one YAML document; %s must have exactly one", c.name)
		return Spec{}, c.ps
	case !errors.Is(err, io.EOF):
		line, msg := yamlErr(err)
		c.add(line, "%s", msg)
		return Spec{}, c.ps
	}

	if len(doc.Content) != 1 {
		c.add(doc.Line, "empty document")
		return Spec{}, c.ps
	}
	root := doc.Content[0]
	if !shapeOK(root, c) {
		return Spec{}, c.ps
	}
	spec := validate(root, off, c)
	sort.SliceStable(c.ps, func(i, j int) bool { return c.ps[i].Line < c.ps[j].Line })
	if len(c.ps) > 0 {
		return Spec{}, c.ps
	}

	// Second guard: a strict typed decode must agree.
	var guard struct {
		Version   any            `yaml:"version"`
		Databases map[string]any `yaml:"databases"`
	}
	gd := yaml.NewDecoder(bytes.NewReader(data))
	gd.KnownFields(true)
	if err := gd.Decode(&guard); err != nil {
		c.add(0, "file does not match the %s schema", c.name)
		return Spec{}, c.ps
	}
	return spec, nil
}

func yamlErr(err error) (int, string) {
	s := err.Error()
	line := 0
	if i := strings.Index(s, "line "); i >= 0 {
		rest := s[i+5:]
		j := 0
		for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
			j++
		}
		line, _ = strconv.Atoi(rest[:j])
	}
	return line, "invalid YAML"
}

// shapeOK enforces the structural limits without following any alias.
func shapeOK(root *yaml.Node, c *collector) bool {
	return shapeOKLimits(root, c, maxNodes, maxDepth)
}

// shapeOKLimits is shapeOK with the node and depth caps of the file's version.
func shapeOKLimits(root *yaml.Node, c *collector, maxNodes, maxDepth int) bool {
	return shapeOKLong(root, c, maxNodes, maxDepth, nil)
}

// shapeOKLong is shapeOKLimits where the scalar nodes in long may be up to
// maxLongScalar bytes (the release and rollback commands of a version 2 file).
// Every other scalar keeps the 128 byte cap.
func shapeOKLong(root *yaml.Node, c *collector, maxNodes, maxDepth int, long map[*yaml.Node]bool) bool {
	nodes := 0
	ok := true
	var walk func(n *yaml.Node, depth int)
	walk = func(n *yaml.Node, depth int) {
		if !ok {
			return
		}
		nodes++
		switch {
		case nodes > maxNodes:
			c.add(n.Line, "file has more than %d values", maxNodes)
			ok = false
		case n.Kind == yaml.AliasNode:
			c.add(n.Line, "aliases are not allowed")
			ok = false
		case n.Anchor != "":
			c.add(n.Line, "anchors are not allowed")
			ok = false
		case n.Style&yaml.TaggedStyle != 0:
			c.add(n.Line, "explicit tags are not allowed")
			ok = false
		case n.Kind == yaml.ScalarNode && n.Tag == "!!merge":
			c.add(n.Line, "merge keys are not allowed")
			ok = false
		case n.Kind == yaml.ScalarNode && long[n] && len(n.Value) > maxLongScalar:
			c.add(n.Line, "value is longer than %d bytes", maxLongScalar)
			ok = false
		case n.Kind == yaml.ScalarNode && !long[n] && len(n.Value) > maxScalar:
			c.add(n.Line, "value is longer than %d bytes", maxScalar)
			ok = false
		case depth > maxDepth:
			c.add(n.Line, "nested deeper than %d levels", maxDepth)
			ok = false
		}
		if !ok {
			return
		}
		for _, ch := range n.Content {
			walk(ch, depth+1)
		}
	}
	walk(root, 1)
	return ok
}

func isNull(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && n.Tag == "!!null" }

// pairs returns key/value pairs of a mapping, reporting duplicate keys.
func pairs(n *yaml.Node, c *collector) (keys, vals []*yaml.Node) {
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			c.add(k.Line, "keys must be plain text")
			continue
		}
		if seen[k.Value] {
			c.add(k.Line, "duplicate key `%s`", show(k.Value))
			continue
		}
		seen[k.Value] = true
		keys = append(keys, k)
		vals = append(vals, v)
	}
	return
}

// majorOf parses a version scalar. ok is false (and a problem is added) on
// anything that is not a plain integer.
func majorOf(n *yaml.Node, kind string, off Offered, c *collector) (int, bool) {
	if !isWholeNumber(n) {
		c.add(n.Line, "version must be a whole number such as %s", off.list(kind))
		return 0, false
	}
	v, _ := strconv.Atoi(n.Value)
	if !off.has(kind, v) {
		c.add(n.Line, "%s version %d is not offered (offered: %s)", kind, v, off.list(kind))
		return 0, false
	}
	return v, true
}

func isWholeNumber(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!int" && intRe.MatchString(n.Value)
}

// badVersionShape reports a malformed version when the engine is unknown, so
// the offered list cannot be consulted. It adds nothing for a valid shape.
func badVersionShape(n *yaml.Node, c *collector) bool {
	if n == nil || isNull(n) || isWholeNumber(n) {
		return false
	}
	c.add(n.Line, "version must be a whole number")
	return true
}

func validate(root *yaml.Node, off Offered, c *collector) Spec {
	spec := Spec{Version: SupportedVersion}
	if root.Kind != yaml.MappingNode {
		c.add(root.Line, "the file must be a mapping with `version` and `databases`")
		return spec
	}
	keys, vals := pairs(root, c)
	for i, k := range keys {
		v := vals[i]
		switch k.Value {
		case "version":
			if v.Kind != yaml.ScalarNode || v.Tag != "!!int" || !intRe.MatchString(v.Value) {
				c.add(v.Line, "version must be the number %d", SupportedVersion)
				continue
			}
			n, _ := strconv.Atoi(v.Value)
			switch {
			case n > SupportedVersion:
				c.add(v.Line, "%s version %d is newer than this Modulo understands (%d). Update Modulo or remove the file.", c.name, n, SupportedVersion)
			case n != SupportedVersion:
				c.add(v.Line, "version must be %d", SupportedVersion)
			}
		case "databases":
			spec.Databases = validateDatabases(v, off, c)
		default:
			c.add(k.Line, "unknown key `%s`. %s cannot set ports, volumes, privileges or networks", show(k.Value), c.name)
		}
	}
	return spec
}

func validateDatabases(n *yaml.Node, off Offered, c *collector) []DB {
	if isNull(n) {
		return nil
	}
	if n.Kind != yaml.MappingNode {
		c.add(n.Line, "`databases` must be a mapping")
		return nil
	}
	keys, vals := pairs(n, c)
	if len(keys) > MaxDatabases {
		c.add(n.Line, "at most %d databases are allowed, found %d", MaxDatabases, len(keys))
		return nil
	}
	var out []DB
	envs := map[string]string{}
	for i, k := range keys {
		name := k.Value
		if !slugRe.MatchString(name) || strings.Contains(name, "--") || strings.HasPrefix(name, "modulo-") {
			c.add(k.Line, "database name `%s` is not valid: use lowercase letters, digits and single dashes, starting with a letter, at most 30 characters, not starting with a reserved prefix", show(name))
			continue
		}
		db, ok := validateSpec(name, k.Line, vals[i], off, c)
		if !ok {
			continue
		}
		if prev, dup := envs[db.Env]; dup {
			c.add(k.Line, "variable %s is already used by database `%s`", db.Env, prev)
			continue
		}
		envs[db.Env] = name
		out = append(out, db)
	}
	return out
}

func validateSpec(name string, line int, v *yaml.Node, off Offered, c *collector) (DB, bool) {
	db := DB{Name: name}
	switch {
	case v.Kind == yaml.ScalarNode:
		if name != Postgres && name != Redis {
			c.add(line, "database `%s`: the only engines are postgres and redis; to use another name, write {type: postgres, version: %d}", show(name), off.DefaultPostgres)
			badVersionShape(v, c)
			return db, false
		}
		db.Kind = name
		db.Version = off.def(db.Kind)
		if !isNull(v) {
			ver, ok := majorOf(v, db.Kind, off, c)
			if !ok {
				return db, false
			}
			db.Version = ver
		}
	case v.Kind == yaml.MappingNode:
		keys, vals := pairs(v, c)
		var typeN, verN, envN *yaml.Node
		bad := false
		for i, k := range keys {
			switch k.Value {
			case "type":
				typeN = vals[i]
			case "version":
				verN = vals[i]
			case "env":
				envN = vals[i]
			default:
				c.add(k.Line, "unknown key `%s` in database `%s`. Only type, version and env are allowed", show(k.Value), name)
				bad = true
			}
		}
		typeOK := typeN != nil && typeN.Kind == yaml.ScalarNode && typeN.Tag == "!!str" &&
			(typeN.Value == Postgres || typeN.Value == Redis)
		switch {
		case typeN == nil:
			c.add(v.Line, "database `%s` is missing `type` (postgres or redis)", name)
			bad = true
		case !typeOK:
			c.add(typeN.Line, "type must be postgres or redis")
			bad = true
		}
		if !typeOK {
			// Engine unknown: the offered list cannot be checked, only the shape.
			if badVersionShape(verN, c) {
				bad = true
			}
		} else {
			db.Kind = typeN.Value
			db.Version = off.def(db.Kind)
			if verN != nil && !isNull(verN) {
				ver, ok := majorOf(verN, db.Kind, off, c)
				if !ok {
					bad = true
				} else {
					db.Version = ver
				}
			}
		}
		if envN != nil && !isNull(envN) {
			switch e := envN.Value; {
			case envN.Kind != yaml.ScalarNode || envN.Tag != "!!str":
				c.add(envN.Line, "env must be a variable name such as DATABASE_URL")
				bad = true
			case !envRe.MatchString(e):
				c.add(envN.Line, "env `%s` is not a valid variable name (use A-Z, 0-9 and _)", show(e))
				bad = true
			case reservedEnv[e] || strings.HasPrefix(e, "MODULO_"):
				c.add(envN.Line, "env `%s` is reserved", e)
				bad = true
			default:
				db.Env = e
			}
		}
		if bad {
			return db, false
		}
	default:
		c.add(v.Line, "database `%s` must be a version number or a mapping", show(name))
		return db, false
	}
	if db.Env == "" {
		if db.Kind == Postgres {
			db.Env = "DATABASE_URL"
		} else {
			db.Env = "REDIS_URL"
		}
	}
	return db, true
}

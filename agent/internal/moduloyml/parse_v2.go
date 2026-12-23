package moduloyml

// Version 2 of modulo.yml: several apps and databases in one file.
//
// Version 1 is untouched. Parse and ParseNamed keep reading version 1 only and
// still refuse a version 2 file, so the build path (which has no version 2
// caller yet) fails safely on one. Version 2 has its own entry points and its
// own result type, so a version 1 caller cannot use a version 2 file by accident.

import (
	"bytes"
	"errors"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Version 2 limits. contracts/changes.go has the same numbers (a test keeps them equal).
const (
	// MaxBytesV2 is the largest accepted version 2 file.
	MaxBytesV2 = 16 * 1024
	// MaxApps is the most entries under `apps`.
	MaxApps    = 8
	maxDepthV2 = 5
	maxNodesV2 = 256
	maxAppDBs  = MaxDatabases
	// MaxCrates is the most entries under the top-level `crates` and in an app's list.
	// contracts.ConfigMaxCrates has the same number (a test keeps them equal).
	MaxCrates    = 5
	maxRootChars = 128
	// SupportedVersionV2 is the schema version ParseV2 reads.
	SupportedVersionV2 = 2
)

// App defaults: the same as the apps table, so a key that is not written
// reads as what the panel would have set.
const (
	DefaultRoot          = "."
	DefaultPort          = 8080
	DefaultHealthTimeout = 60
	DefaultMemory        = 256
	DefaultCPU           = 500
	DefaultReadOnly      = true
	// DefaultReleaseTimeout is in seconds; the same as apps.release_timeout_seconds.
	DefaultReleaseTimeout = 600
)

// Release command limits. contracts/release.go has the same numbers (a test keeps them equal).
const (
	maxCommandChars   = 1024
	minReleaseTimeout = 30
	maxReleaseTimeout = 1800
)

// The keys of an app. Written lists them in this order.
const (
	KeyRoot          = "root"
	KeyPort          = "port"
	KeyHealth        = "health"
	KeyHealthTimeout = "health_timeout"
	KeyMemory        = "memory"
	KeyCPU           = "cpu"
	KeyReadOnly      = "read_only"
	KeyDatabases     = "databases"
	// The release command, its timeout and the rollback command.
	KeyRelease        = "release"
	KeyReleaseTimeout = "release_timeout"
	KeyRollback       = "rollback"
	// The crates an app is linked to (names declared under the top-level `crates`).
	KeyCrates = "crates"
)

var appKeyOrder = []string{KeyRoot, KeyPort, KeyHealth, KeyHealthTimeout, KeyMemory, KeyCPU, KeyReadOnly, KeyDatabases,
	KeyRelease, KeyReleaseTimeout, KeyRollback, KeyCrates}

var (
	portRe    = regexp.MustCompile(`^[0-9]{1,5}$`)
	rootRe    = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	healthRe  = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@%/?-]*$`)
	appSlugRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	// crateSlugRe, crateQuota* and crateEnvPrefixRe mirror contracts/crates.go (a test keeps them equal).
	crateSlugRe      = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`)
	crateEnvPrefixRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,24}_$`)
	appReserve       = map[string]bool{"modulo": true, "edge": true, "www": true, "api": true, "s3": true}
)

// App is one validated app of a version 2 file. Every field holds the value to
// use: the one written, or the default when the key was not written. Written
// says which keys the file wrote; only those become file-owned (a default is
// not ownership).
type App struct {
	Name          string // slug, identity in the project
	Root          string // directory in the repo, "." for the root
	Port          int
	Health        string // "" means a TCP check
	HealthTimeout int    // seconds
	Memory        int    // MB
	CPU           int    // thousandths of a core
	ReadOnly      bool   // read-only root filesystem
	Databases     []string
	// Crates are the crate names the app is linked to (nil when the key was not written).
	Crates []string
	// Release and Rollback are one-line shell commands ("" when not written).
	Release string
	// ReleaseTimeout is in seconds.
	ReleaseTimeout int
	Rollback       string
	// Written lists the keys the file wrote for this app (KeyRoot and so on), in a
	// fixed order.
	Written []string
}

// Wrote reports whether the file wrote key for this app.
func (a App) Wrote(key string) bool {
	for _, k := range a.Written {
		if k == key {
			return true
		}
	}
	return false
}

// Crate is one crate declared under the top-level `crates` of a version 2 file.
// QuotaMB and EnvPrefix hold the value to use: the one written, or the default.
// WroteQuota and WrotePrefix say which the file wrote; a default is not an ask, so
// the planner only compares a value that was written.
type Crate struct {
	Name        string
	QuotaMB     int
	EnvPrefix   string
	WroteQuota  bool
	WrotePrefix bool
}

// Crate defaults: the same as contracts.CrateQuotaDefaultMB and CrateDefaultEnvPrefix.
const (
	DefaultCrateQuotaMB   = 5120
	DefaultCrateEnvPrefix = "S3_"
	minCrateQuotaMB       = 100
	maxCrateQuotaMB       = 10240
)

// SpecV2 is a fully validated version 2 file. It is a different type from Spec
// on purpose.
type SpecV2 struct {
	Version   int
	Apps      []App
	Databases []DB
	Crates    []Crate
}

// File is the result of ParseFile: exactly one of V1 and V2 is set.
type File struct {
	Version int
	V1      *Spec
	V2      *SpecV2
}

// ParseV2 reads and validates a version 2 file named FileName. See ParseV2Named.
func ParseV2(r io.Reader, off Offered) (SpecV2, []Problem) {
	return ParseV2Named(r, off, FileName)
}

// ParseV2Named reads and validates a version 2 file; name is the file name used
// in every message. Anything that is not version 2 is a problem (an empty file
// too). When the returned problems are non-empty the SpecV2 must not be used.
func ParseV2Named(r io.Reader, off Offered, name string) (SpecV2, []Problem) {
	c := &collector{name: name}
	data, err := io.ReadAll(io.LimitReader(r, MaxBytesV2+1))
	if err != nil {
		c.add(0, "cannot read the file")
		return SpecV2{}, c.ps
	}
	return parseV2Bytes(data, off, c)
}

// ParseFile reads a modulo.yml of either version. The version is read first and
// then the matching rules apply: version 2 gets the version 2 rules and limits,
// everything else gets exactly the version 1 rules, limits and messages.
func ParseFile(r io.Reader, off Offered, name string) (File, []Problem) {
	data, err := io.ReadAll(io.LimitReader(r, MaxBytesV2+1))
	if err != nil {
		c := &collector{name: name}
		c.add(0, "cannot read the file")
		return File{}, c.ps
	}
	if peekVersion(data) == SupportedVersionV2 {
		spec, ps := parseV2Bytes(data, off, &collector{name: name})
		if len(ps) > 0 {
			return File{}, ps
		}
		return File{Version: SupportedVersionV2, V2: &spec}, nil
	}
	spec, ps := ParseNamed(bytes.NewReader(data), off, name)
	if len(ps) > 0 {
		return File{}, ps
	}
	return File{Version: spec.Version, V1: &spec}, nil
}

// IsVersion2 reports whether data is a version 2 file by its `version: 2` line
// alone (the file may still be invalid). The build uses it to ignore such a file.
func IsVersion2(data []byte) bool { return peekVersion(data) == SupportedVersionV2 }

// peekVersion returns 2 only for a file whose top level is a mapping with a
// plain integer `version: 2`. Anything else is 0 and goes to the version 1
// parser, which says what is wrong. It never expands an alias.
func peekVersion(data []byte) int {
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return 0
	}
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&doc); err != nil || len(doc.Content) != 1 {
		return 0
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return 0
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Kind == yaml.ScalarNode && k.Value == "version" && v.Kind == yaml.ScalarNode &&
			v.Tag == "!!int" && v.Value == "2" {
			return SupportedVersionV2
		}
	}
	return 0
}

func parseV2Bytes(data []byte, off Offered, c *collector) (SpecV2, []Problem) {
	if len(data) > MaxBytesV2 {
		c.add(0, "file is larger than %d KiB", MaxBytesV2/1024)
		return SpecV2{}, c.ps
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		c.add(0, "file is not valid UTF-8 text")
		return SpecV2{}, c.ps
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			c.add(0, "version 2 needs `version: 2`")
			return SpecV2{}, c.ps
		}
		line, msg := yamlErr(err)
		c.add(line, "%s", msg)
		return SpecV2{}, c.ps
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case err == nil:
		c.add(extra.Line, "more than one YAML document; %s must have exactly one", c.name)
		return SpecV2{}, c.ps
	case !errors.Is(err, io.EOF):
		line, msg := yamlErr(err)
		c.add(line, "%s", msg)
		return SpecV2{}, c.ps
	}
	if len(doc.Content) != 1 {
		c.add(doc.Line, "empty document")
		return SpecV2{}, c.ps
	}
	root := doc.Content[0]
	if !shapeOKLong(root, c, maxNodesV2, maxDepthV2, commandNodes(root)) {
		return SpecV2{}, c.ps
	}
	spec := validateV2(root, off, c)
	sort.SliceStable(c.ps, func(i, j int) bool { return c.ps[i].Line < c.ps[j].Line })
	if len(c.ps) > 0 {
		return SpecV2{}, c.ps
	}

	// Second guard: a strict typed decode must agree.
	var guard struct {
		Version   any                       `yaml:"version"`
		Apps      map[string]map[string]any `yaml:"apps"`
		Databases map[string]any            `yaml:"databases"`
		Crates    map[string]any            `yaml:"crates"`
	}
	gd := yaml.NewDecoder(bytes.NewReader(data))
	gd.KnownFields(true)
	if err := gd.Decode(&guard); err != nil {
		c.add(0, "file does not match the %s schema", c.name)
		return SpecV2{}, c.ps
	}
	return spec, nil
}

// commandNodes finds the value nodes of `release` and `rollback` under
// apps.<name> by walking mappings only (no alias is followed; a file with an
// alias is refused by the shape check anyway). Only these may exceed the 128
// byte scalar cap, up to maxLongScalar.
func commandNodes(root *yaml.Node) map[*yaml.Node]bool {
	out := map[*yaml.Node]bool{}
	if root.Kind != yaml.MappingNode {
		return out
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "apps" || root.Content[i+1].Kind != yaml.MappingNode {
			continue
		}
		apps := root.Content[i+1]
		for j := 0; j+1 < len(apps.Content); j += 2 {
			app := apps.Content[j+1]
			if app.Kind != yaml.MappingNode {
				continue
			}
			for k := 0; k+1 < len(app.Content); k += 2 {
				if key := app.Content[k].Value; key == KeyRelease || key == KeyRollback {
					out[app.Content[k+1]] = true
				}
			}
		}
	}
	return out
}

// forbiddenKey says why a key that belongs in the panel is refused, or "".
func forbiddenKey(key string) string {
	switch key {
	case "env", "environment":
		return "environment variables are not set in modulo.yml. Set them in the panel"
	case "domain", "domains":
		return "domains are not set in modulo.yml. Set them in the panel"
	}
	return ""
}

func validateV2(root *yaml.Node, off Offered, c *collector) SpecV2 {
	spec := SpecV2{Version: SupportedVersionV2}
	if root.Kind != yaml.MappingNode {
		c.add(root.Line, "the file must be a mapping with `version`, `apps`, `databases` and `crates`")
		return spec
	}
	keys, vals := pairs(root, c)
	var appsN, dbsN, cratesN *yaml.Node
	haveVersion := false
	for i, k := range keys {
		v := vals[i]
		switch k.Value {
		case "version":
			haveVersion = true
			if v.Kind != yaml.ScalarNode || v.Tag != "!!int" || v.Value != "2" {
				c.add(v.Line, "version must be the number %d", SupportedVersionV2)
			}
		case "apps":
			appsN = v
		case "databases":
			dbsN = v
		case "crates":
			cratesN = v
		default:
			if msg := forbiddenKey(k.Value); msg != "" {
				c.add(k.Line, "`%s`: %s", show(k.Value), msg)
			} else {
				c.add(k.Line, "unknown key `%s`. Only version, apps, databases and crates are allowed at the top of %s", show(k.Value), c.name)
			}
		}
	}
	if !haveVersion {
		c.add(root.Line, "version 2 needs `version: 2`")
	}

	// Databases first: apps refer to them by name.
	declared := map[string]bool{}
	envOf := map[string]string{} // database name -> env
	if dbsN != nil && !isNull(dbsN) && dbsN.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(dbsN.Content); i += 2 {
			if dbsN.Content[i].Kind == yaml.ScalarNode {
				declared[dbsN.Content[i].Value] = true
			}
		}
	}
	if dbsN != nil {
		spec.Databases = validateDatabases(dbsN, off, c)
		for _, d := range spec.Databases {
			envOf[d.Name] = d.Env
		}
	}
	crateIn := map[string]string{} // crate name -> effective env prefix
	if cratesN != nil {
		spec.Crates = validateCrates(cratesN, c)
		for _, cr := range spec.Crates {
			crateIn[cr.Name] = cr.EnvPrefix
		}
	}
	if appsN != nil {
		spec.Apps = validateApps(appsN, declared, envOf, crateDecl{declared: crateIn, node: cratesN}, c)
	}
	return spec
}

func validateApps(n *yaml.Node, declared map[string]bool, envOf map[string]string, cd crateDecl, c *collector) []App {
	if isNull(n) {
		return nil
	}
	if n.Kind != yaml.MappingNode {
		c.add(n.Line, "`apps` must be a mapping of app names")
		return nil
	}
	keys, vals := pairs(n, c)
	if len(keys) > MaxApps {
		c.add(n.Line, "at most %d apps are allowed, found %d", MaxApps, len(keys))
		return nil
	}
	var out []App
	for i, k := range keys {
		name := k.Value
		switch {
		case !appSlugRe.MatchString(name) || len(name) > 40 || strings.Contains(name, "--"):
			c.add(k.Line, "app name `%s` is not valid: use lowercase letters, digits and single dashes, at most 40 characters", show(name))
			continue
		case appReserve[name] || strings.HasPrefix(name, "dbg-"):
			c.add(k.Line, "app name `%s` is reserved", show(name))
			continue
		}
		app, ok := validateApp(name, vals[i], declared, envOf, cd, c)
		if ok {
			out = append(out, app)
		}
	}
	return out
}

func validateApp(name string, v *yaml.Node, declared map[string]bool, envOf map[string]string, cd crateDecl, c *collector) (App, bool) {
	app := App{
		Name: name, Root: DefaultRoot, Port: DefaultPort, HealthTimeout: DefaultHealthTimeout,
		Memory: DefaultMemory, CPU: DefaultCPU, ReadOnly: DefaultReadOnly,
		ReleaseTimeout: DefaultReleaseTimeout,
	}
	if isNull(v) { // `shop:` with nothing under it: the app exists, nothing is written
		return app, true
	}
	if v.Kind != yaml.MappingNode {
		c.add(v.Line, "app `%s` must be a mapping of settings (or left empty)", show(name))
		return app, false
	}
	keys, vals := pairs(v, c)
	bad := false
	written := map[string]bool{}
	for i, k := range keys {
		val := vals[i]
		ok := true
		switch k.Value {
		case KeyRoot:
			app.Root, ok = rootValue(name, val, c)
		case KeyPort:
			app.Port, ok = intValue(name, KeyPort, val, 1, 65535, c)
		case KeyHealth:
			app.Health, ok = healthValue(name, val, c)
		case KeyHealthTimeout:
			app.HealthTimeout, ok = intValue(name, KeyHealthTimeout, val, 10, 300, c)
		case KeyMemory:
			app.Memory, ok = intValue(name, KeyMemory, val, 64, 4096, c)
		case KeyCPU:
			app.CPU, ok = intValue(name, KeyCPU, val, 100, 4000, c)
		case KeyReadOnly:
			switch {
			case val.Kind == yaml.ScalarNode && val.Tag == "!!bool" && (val.Value == "true" || val.Value == "false"):
				app.ReadOnly = val.Value == "true"
			default:
				c.add(val.Line, "app `%s`: read_only must be true or false", show(name))
				ok = false
			}
		case KeyDatabases:
			app.Databases, ok = appDatabases(name, val, declared, envOf, c)
		case KeyCrates:
			app.Crates, ok = appCrates(name, val, cd, c)
		case KeyRelease:
			app.Release, ok = commandValue(name, KeyRelease, val, c)
		case KeyReleaseTimeout:
			app.ReleaseTimeout, ok = intValue(name, KeyReleaseTimeout, val, minReleaseTimeout, maxReleaseTimeout, c)
		case KeyRollback:
			app.Rollback, ok = commandValue(name, KeyRollback, val, c)
		default:
			if msg := forbiddenKey(k.Value); msg != "" {
				c.add(k.Line, "app `%s`: `%s`: %s", show(name), show(k.Value), msg)
			} else {
				c.add(k.Line, "unknown key `%s` in app `%s`. Only root, port, health, health_timeout, memory, cpu, read_only, databases, release, release_timeout, rollback and crates are allowed", show(k.Value), show(name))
			}
			ok = false
		}
		if !ok {
			bad = true
			continue
		}
		written[k.Value] = true
	}
	if bad {
		return app, false
	}
	for _, k := range appKeyOrder {
		if written[k] {
			app.Written = append(app.Written, k)
		}
	}
	return app, true
}

func intValue(app, key string, n *yaml.Node, lo, hi int, c *collector) (int, bool) {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!int" || !portRe.MatchString(n.Value) {
		c.add(n.Line, "app `%s`: %s must be a whole number from %d to %d. Remove the line to leave it to the panel", show(app), key, lo, hi)
		return 0, false
	}
	v, _ := strconv.Atoi(n.Value)
	if v < lo || v > hi {
		c.add(n.Line, "app `%s`: %s must be from %d to %d", show(app), key, lo, hi)
		return 0, false
	}
	return v, true
}

// badCommandRune is a control character, a Unicode line separator or a bidi
// formatting mark: all can make a command read differently from what runs.
// Mirrors the panel's shellCommand rule.
func badCommandRune(r rune) bool {
	switch {
	case unicode.IsControl(r):
		return true
	case r == 0x2028 || r == 0x2029 || r == 0x200e || r == 0x200f:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// commandValue checks a release or rollback command: a plain string of one
// line, 1 to 1024 characters, no control characters (so no newline, ESC or
// NUL), and not only whitespace. The text is the user's own shell command; it
// is never interpolated by Modulo.
func commandValue(app, key string, n *yaml.Node, c *collector) (string, bool) {
	s := n.Value
	switch {
	case n.Kind != yaml.ScalarNode || n.Tag != "!!str":
		c.add(n.Line, "app `%s`: %s must be text on one line, such as `npx prisma migrate deploy`. Put a value in quotes if YAML reads it as something else", show(app), key)
	case s == "":
		c.add(n.Line, "app `%s`: %s is empty. Remove the line to have no %s command", show(app), key, key)
	case strings.TrimSpace(s) == "":
		c.add(n.Line, "app `%s`: %s is only spaces", show(app), key)
	case utf8.RuneCountInString(s) > maxCommandChars:
		c.add(n.Line, "app `%s`: %s is longer than %d characters. Use a script in your image", show(app), key, maxCommandChars)
	case strings.IndexFunc(s, badCommandRune) >= 0:
		c.add(n.Line, "app `%s`: %s must be one line with no control characters. Join steps with && or use a script in your image", show(app), key)
	default:
		return s, true
	}
	return "", false
}

func rootValue(app string, n *yaml.Node, c *collector) (string, bool) {
	s := n.Value
	switch {
	case n.Kind != yaml.ScalarNode || n.Tag != "!!str":
		c.add(n.Line, "app `%s`: root must be a directory path such as services/api", show(app))
	case s == ".":
		return ".", true
	case s == "" || len(s) > maxRootChars || !rootRe.MatchString(s) || strings.HasPrefix(s, "/") ||
		path.Clean(s) != s || s == ".." || strings.HasPrefix(s, "../"):
		c.add(n.Line, "app `%s`: root `%s` must be a plain relative path (letters, digits, . _ - and /, no .. and no leading, trailing or doubled slash)", show(app), show(s))
	default:
		return s, true
	}
	return "", false
}

func healthValue(app string, n *yaml.Node, c *collector) (string, bool) {
	s := n.Value
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" || len(s) >= 200 || !healthRe.MatchString(s) {
		c.add(n.Line, "app `%s`: health must be a path starting with /, such as /healthz", show(app))
		return "", false
	}
	return s, true
}

func appDatabases(app string, n *yaml.Node, declared map[string]bool, envOf map[string]string, c *collector) ([]string, bool) {
	if n.Kind != yaml.SequenceNode {
		c.add(n.Line, "app `%s`: databases must be a list of database names, such as [main]", show(app))
		return nil, false
	}
	if len(n.Content) > maxAppDBs {
		c.add(n.Line, "app `%s`: at most %d databases per app", show(app), maxAppDBs)
		return nil, false
	}
	ok := true
	seen := map[string]bool{}
	envs := map[string]string{}
	out := []string{}
	for _, it := range n.Content {
		if it.Kind != yaml.ScalarNode || it.Tag != "!!str" {
			c.add(it.Line, "app `%s`: each database must be a name such as main", show(app))
			ok = false
			continue
		}
		dn := it.Value
		switch {
		case !declared[dn]:
			c.add(it.Line, "app `%s`: database `%s` is not declared under `databases`", show(app), show(dn))
			ok = false
			continue
		case seen[dn]:
			c.add(it.Line, "app `%s`: database `%s` is listed twice", show(app), show(dn))
			ok = false
			continue
		}
		seen[dn] = true
		if env, known := envOf[dn]; known {
			if prev, dup := envs[env]; dup {
				c.add(it.Line, "app `%s`: databases `%s` and `%s` both use variable %s", show(app), show(prev), show(dn), env)
				ok = false
			}
			envs[env] = dn
		}
		out = append(out, dn)
	}
	return out, ok
}

// crateDecl is what apps need to know about the top-level `crates`: the declared
// names with their effective env prefixes. node is the mapping (nil when absent);
// a name that failed validation there is still "declared", so an app that lists it
// is not blamed twice.
type crateDecl struct {
	declared map[string]string
	node     *yaml.Node
}

func (d crateDecl) has(name string) bool {
	if _, ok := d.declared[name]; ok {
		return true
	}
	if d.node != nil && d.node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(d.node.Content); i += 2 {
			if d.node.Content[i].Kind == yaml.ScalarNode && d.node.Content[i].Value == name {
				return true
			}
		}
	}
	return false
}

// validateCrates reads the top-level `crates` mapping: at most MaxCrates names,
// each with only quota_mb and env_prefix.
func validateCrates(n *yaml.Node, c *collector) []Crate {
	if isNull(n) {
		return nil
	}
	if n.Kind != yaml.MappingNode {
		c.add(n.Line, "`crates` must be a mapping of crate names")
		return nil
	}
	keys, vals := pairs(n, c)
	if len(keys) > MaxCrates {
		c.add(n.Line, "at most %d crates are allowed, found %d", MaxCrates, len(keys))
		return nil
	}
	var out []Crate
	for i, k := range keys {
		name := k.Value
		if !crateSlugRe.MatchString(name) || strings.Contains(name, "--") || strings.HasPrefix(name, "modulo-") {
			c.add(k.Line, "crate name `%s` is not valid: use lowercase letters, digits and single dashes, starting with a letter, at most 30 characters, not starting with a reserved prefix", show(name))
			continue
		}
		cr, ok := validateCrate(name, vals[i], c)
		if ok {
			out = append(out, cr)
		}
	}
	return out
}

func validateCrate(name string, v *yaml.Node, c *collector) (Crate, bool) {
	cr := Crate{Name: name, QuotaMB: DefaultCrateQuotaMB, EnvPrefix: DefaultCrateEnvPrefix}
	if isNull(v) {
		return cr, true
	}
	if v.Kind != yaml.MappingNode {
		c.add(v.Line, "crate `%s` must be a mapping with quota_mb and env_prefix (or left empty, as {})", show(name))
		return cr, false
	}
	keys, vals := pairs(v, c)
	ok := true
	for i, k := range keys {
		val := vals[i]
		switch k.Value {
		case "quota_mb":
			if val.Kind != yaml.ScalarNode || val.Tag != "!!int" || !portRe.MatchString(val.Value) {
				c.add(val.Line, "crate `%s`: quota_mb must be a whole number from %d to %d", show(name), minCrateQuotaMB, maxCrateQuotaMB)
				ok = false
				continue
			}
			q, _ := strconv.Atoi(val.Value)
			if q < minCrateQuotaMB || q > maxCrateQuotaMB {
				c.add(val.Line, "crate `%s`: quota_mb must be from %d to %d", show(name), minCrateQuotaMB, maxCrateQuotaMB)
				ok = false
				continue
			}
			cr.QuotaMB, cr.WroteQuota = q, true
		case "env_prefix":
			p := val.Value
			switch {
			case val.Kind != yaml.ScalarNode || val.Tag != "!!str":
				c.add(val.Line, "crate `%s`: env_prefix must be text such as UPLOADS_S3_", show(name))
				ok = false
			case !crateEnvPrefixRe.MatchString(p):
				c.add(val.Line, "crate `%s`: env_prefix `%s` is not valid: use capital letters, digits and _, start with a letter, end with _, at most 25 characters (for example UPLOADS_S3_)", show(name), show(p))
				ok = false
			case strings.HasPrefix(p, "MODULO_"):
				c.add(val.Line, "crate `%s`: env_prefix `%s` is reserved", show(name), show(p))
				ok = false
			default:
				cr.EnvPrefix, cr.WrotePrefix = p, true
			}
		default:
			c.add(k.Line, "unknown key `%s` in crate `%s`. Only quota_mb and env_prefix are allowed", show(k.Value), show(name))
			ok = false
		}
	}
	return cr, ok
}

// appCrates reads an app's list of crate names: each declared, none twice, at
// most MaxCrates, and no two with the same effective env prefix.
func appCrates(app string, n *yaml.Node, cd crateDecl, c *collector) ([]string, bool) {
	if n.Kind != yaml.SequenceNode {
		c.add(n.Line, "app `%s`: crates must be a list of crate names, such as [uploads]", show(app))
		return nil, false
	}
	if len(n.Content) > MaxCrates {
		c.add(n.Line, "app `%s`: at most %d crates per app", show(app), MaxCrates)
		return nil, false
	}
	ok := true
	seen := map[string]bool{}
	prefixes := map[string]string{}
	out := []string{}
	for _, it := range n.Content {
		if it.Kind != yaml.ScalarNode || it.Tag != "!!str" {
			c.add(it.Line, "app `%s`: each crate must be a name such as uploads", show(app))
			ok = false
			continue
		}
		cn := it.Value
		switch {
		case !cd.has(cn):
			c.add(it.Line, "app `%s`: crate `%s` is not declared under `crates`", show(app), show(cn))
			ok = false
			continue
		case seen[cn]:
			c.add(it.Line, "app `%s`: crate `%s` is listed twice", show(app), show(cn))
			ok = false
			continue
		}
		seen[cn] = true
		if p, known := cd.declared[cn]; known {
			if prev, dup := prefixes[p]; dup {
				c.add(it.Line, "app `%s`: crates `%s` and `%s` both use the variable prefix %s. Give one an env_prefix, such as EXPORTS_S3_", show(app), show(prev), show(cn), p)
				ok = false
			}
			prefixes[p] = cn
		}
		out = append(out, cn)
	}
	return out, ok
}

package moduloyml

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// modulo.yml has no way to ask for a privileged container, a
// capability, a device, a volume, a host namespace, a port or another user.
// Every such key is a problem, and a valid file only ever yields Spec{Version,
// Databases}, so nothing in it can reach a Docker option of an app container.

func TestHostileKeysAreRejected(t *testing.T) {
	keys := []string{
		"privileged", "cap_add", "cap_drop", "devices", "volumes", "network_mode", "networks", "pid", "ipc",
		"security_opt", "user", "ports", "expose", "mem_limit", "pids_limit", "read_only", "tmpfs", "sysctls",
		"extra_hosts", "entrypoint", "command", "image", "build", "env", "environment", "services", "restart",
	}
	for _, k := range keys {
		for name, doc := range map[string]string{
			"top level":         "version: 1\n" + k + ": true\n",
			"top level mapping": "version: 1\n" + k + ":\n  - ALL\n",
			"in a database":     "version: 1\ndatabases:\n  main:\n    type: postgres\n    " + k + ": true\n",
		} {
			if k == "env" && name == "in a database" {
				continue // env is a real database key (the variable name); covered below
			}
			spec, problems := Parse(strings.NewReader(doc), off)
			if len(problems) == 0 {
				t.Errorf("%s %q: accepted, want an unknown-key problem", name, k)
				continue
			}
			if !strings.Contains(problems[0].Msg, "unknown key") {
				t.Errorf("%s %q: problem %q is not a clear unknown-key error", name, k, problems[0].Msg)
			}
			if !reflect.DeepEqual(spec, Spec{}) {
				t.Errorf("%s %q: a rejected file must give an empty Spec, got %+v", name, k, spec)
			}
		}
	}
}

func TestHostileValuesInAllowedKeys(t *testing.T) {
	for name, doc := range map[string]string{
		"env is a docker option":   "version: 1\ndatabases:\n  main:\n    type: postgres\n    env: \"--privileged\"\n",
		"env reserved":             "version: 1\ndatabases:\n  main:\n    type: postgres\n    env: LD_PRELOAD\n",
		"env MODULO_ prefix":       "version: 1\ndatabases:\n  main:\n    type: postgres\n    env: MODULO_AGENT_KEY\n",
		"type is an image":         "version: 1\ndatabases:\n  main:\n    type: \"postgres:latest\"\n",
		"type with newline":        "version: 1\ndatabases:\n  main:\n    type: \"postgres\\n  privileged: true\"\n",
		"version is a string":      "version: 1\ndatabases:\n  postgres: \"17; privileged\"\n",
		"name tries a path":        "version: 1\ndatabases:\n  \"../etc\":\n    type: redis\n",
		"name starts with modulo-": "version: 1\ndatabases:\n  modulo-agent:\n    type: redis\n",
		"anchor and merge":         "version: 1\nx: &a\n  privileged: true\ndatabases:\n  main:\n    <<: *a\n    type: redis\n",
		"explicit tag":             "version: 1\ndatabases:\n  main: !!map {type: redis}\n",
	} {
		if _, problems := Parse(strings.NewReader(doc), off); len(problems) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A valid file's whole result is two fields. If someone adds a field to Spec or
// DB (for example a memory limit), this fails and the change gets a review.
func TestSpecHasNoContainerFields(t *testing.T) {
	names := func(v any) []string {
		var out []string
		rt := reflect.TypeOf(v)
		for i := 0; i < rt.NumField(); i++ {
			out = append(out, rt.Field(i).Name)
		}
		sort.Strings(out)
		return out
	}
	if got, want := names(Spec{}), []string{"Databases", "Version"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Spec fields %v, want %v", got, want)
	}
	if got, want := names(DB{}), []string{"Env", "Kind", "Name", "Version"}; !reflect.DeepEqual(got, want) {
		t.Errorf("DB fields %v, want %v", got, want)
	}
}

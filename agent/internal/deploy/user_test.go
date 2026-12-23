package deploy

import (
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// An image's own USER of "+0" or "-0" is uid 0 to
// Docker (it parses the number with Atoi), and a name can map to uid 0 in the
// image's /etc/passwd. The agent now sends only a numeric uid:gid and never
// uid 0 (ResolveAppUser).
func TestAppUserRefusesNumericSpellingsOfRoot(t *testing.T) {
	for _, u := range []string{"+0", "-0", "+0:+0", "0:+0", "+00", "00", "0:0", "+0:1000", "-0:5"} {
		if got := AppUser(u); got != FallbackUser {
			t.Errorf("AppUser(%q) = %q, want %q", u, got, FallbackUser)
		}
		got, err := ResolveAppUser(u, nil, nil)
		if err != nil || got != FallbackUser {
			t.Errorf("ResolveAppUser(%q) = %q, %v; want %q", u, got, err, FallbackUser)
		}
	}
}

const (
	testPasswd = "root:x:0:0:root:/root:/bin/sh\n" +
		"toor:x:0:0:second root:/root:/bin/sh\n" +
		"# a comment\n\n" +
		"app:x:1001:1002:app:/home/app:/bin/false\n" +
		"nonroot:x:65532:65532::/home/nonroot:/sbin/nologin\n"
	testGroup = "root:x:0:\nwheel:x:0:\nappgrp:x:1002:\nnonroot:x:65532:\n"
)

func TestResolveAppUser(t *testing.T) {
	cases := []struct {
		name, user, passwd, group string
		want                      string // "" = must be refused
	}{
		{"empty is fallback", "", testPasswd, testGroup, "1000:1000"},
		{"root name is fallback", "root", testPasswd, testGroup, "1000:1000"},
		{"root:root is fallback", "root:root", testPasswd, testGroup, "1000:1000"},
		{"0", "0", testPasswd, testGroup, "1000:1000"},
		{"00", "00", testPasswd, testGroup, "1000:1000"},
		{"0:0", "0:0", testPasswd, testGroup, "1000:1000"},
		{"+0:1000 uid 0 is root", "+0:1000", testPasswd, testGroup, "1000:1000"},
		{"-0", "-0", testPasswd, testGroup, "1000:1000"},
		{"1000:0 keeps gid 0", "1000:0", testPasswd, testGroup, "1000:0"},
		{"numeric non-root", "1001:1002", testPasswd, testGroup, "1001:1002"},
		{"plus and zeros are normalised", "+01001:+5", testPasswd, testGroup, "1001:5"},
		{"uid alone known in passwd takes its gid", "1001", testPasswd, testGroup, "1001:1002"},
		{"uid alone unknown gets gid 0, as Docker", "4242", testPasswd, testGroup, "4242:0"},
		{"distroless nonroot:nonroot", "nonroot:nonroot", testPasswd, testGroup, "65532:65532"},
		{"distroless 65532", "65532", testPasswd, testGroup, "65532:65532"},
		{"65532:65532 with no files", "65532:65532", "", "", "65532:65532"},
		{"normal name", "app", testPasswd, testGroup, "1001:1002"},
		{"name with group name", "app:appgrp", testPasswd, testGroup, "1001:1002"},
		{"name with numeric group", "app:77", testPasswd, testGroup, "1001:77"},
		{"gid 0 by name is allowed", "app:wheel", testPasswd, testGroup, "1001:0"},
		{"name that maps to uid 0 is refused", "toor", testPasswd, testGroup, ""},
		{"name that maps to uid 0, with group, is refused", "toor:appgrp", testPasswd, testGroup, ""},
		{"missing name is refused", "ghost", testPasswd, testGroup, ""},
		{"name with no passwd file is refused", "app", "", "", ""},
		{"missing group name is refused", "app:ghost", testPasswd, testGroup, ""},
		{"group name with no group file is refused", "1001:wheel", testPasswd, "", ""},
		{"negative uid is refused", "-5", testPasswd, testGroup, ""},
		{"negative gid is refused", "1000:-1", testPasswd, testGroup, ""},
		{"space is not a number", " 0", testPasswd, testGroup, ""},
		{"passwd line named 1000 with uid 0 beats a numeric 1000", "1000", "1000:x:0:0::/:/bin/sh\n", "", ""},
		{"passwd line named 1000 also breaks the fallback", "", "1000:x:0:0::/:/bin/sh\n", "", ""},
		{"group named 1000 with another gid breaks 1000:1000", "app", "app:x:1000:1000::/:/bin/sh\n", "1000:x:5:\n", ""},
	}
	for _, c := range cases {
		got, err := ResolveAppUser(c.user, []byte(c.passwd), []byte(c.group))
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: ResolveAppUser(%q) = %q, want an error", c.name, c.user, got)
			} else if !strings.Contains(err.Error(), "Fix the Dockerfile") {
				t.Errorf("%s: error does not say how to fix it: %v", c.name, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: ResolveAppUser(%q) = %q, %v; want %q", c.name, c.user, got, err, c.want)
			continue
		}
		if !dockerx.IsNumericUser(got) {
			t.Errorf("%s: %q is not a plain numeric uid:gid", c.name, got)
		}
	}
}

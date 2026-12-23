package dockerx

import "testing"

func TestIsRootUserSpellings(t *testing.T) {
	for _, u := range []string{"", "root", "root:root", "0", "00", "+0", "-0", "0:0", "+0:+0", "+0:1000", "-0:5", "000:7"} {
		if !IsRootUser(u) {
			t.Errorf("IsRootUser(%q) = false", u)
		}
	}
	for _, u := range []string{"1000", "1000:0", "nonroot", "+5", "65532:65532", "toor", " 0"} {
		if IsRootUser(u) {
			t.Errorf("IsRootUser(%q) = true", u)
		}
	}
}

func TestIsNumericUser(t *testing.T) {
	for _, u := range []string{"1000:1000", "1:0", "65532:65532"} {
		if !IsNumericUser(u) {
			t.Errorf("IsNumericUser(%q) = false", u)
		}
	}
	for _, u := range []string{"", "1000", "node", "0:0", "+5:5", "05:5", "5:05", "5:-1", "-5:5", "1000:nonroot", "5:5:5"} {
		if IsNumericUser(u) {
			t.Errorf("IsNumericUser(%q) = true", u)
		}
	}
}

func TestExecUser(t *testing.T) {
	pw := []byte("a:x:10:20::/:/bin/sh\n#c\nbad line\nb:x:+11:21::/:/bin/sh\n")
	gr := []byte("g:x:30:\n")
	for _, c := range []struct {
		in       string
		uid, gid int
		ok       bool
	}{
		{"a", 10, 20, true}, {"10", 10, 20, true}, {"a:g", 10, 30, true}, {"b", 11, 21, true},
		{"99", 99, 0, true}, {"99:30", 99, 30, true}, {"99:g", 99, 30, true},
		{"nope", 0, 0, false}, {"a:nope", 0, 0, false}, {"-1", 0, 0, false},
	} {
		uid, gid, err := ExecUser(c.in, pw, gr)
		if (err == nil) != c.ok || (c.ok && (uid != c.uid || gid != c.gid)) {
			t.Errorf("ExecUser(%q) = %d:%d, %v", c.in, uid, gid, err)
		}
	}
}

package dockerx

import (
	"bufio"
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// This file decides which numeric uid:gid an image's USER means. The agent
// never hands an image's USER string to Docker: it resolves it here, against
// the image's own /etc/passwd and /etc/group, and sends numbers only.
// The lookup follows moby's GetExecUser (the code the daemon runs when
// it starts a container), so the agent and the daemon agree:
//
//   - a user or group argument matches the first line whose NAME equals it or
//     whose id, written with strconv.Itoa, equals it (so a passwd line named
//     "1000" with uid 0 would win over a real uid 1000: callers re-resolve the
//     final numeric string to notice that);
//   - otherwise a number is parsed with strconv.Atoi (which accepts "+5", "-0",
//     "007" but not " 5"), and anything else is an error;
//   - with no group argument the gid is the matched passwd line's gid, or 0 when
//     the uid is only a number that passwd does not know.

// ParseID reads a uid or gid the way Docker, runc and moby do: strconv.Atoi.
// "+0", "-0" and "00" are all 0. A name, an empty string or a string with
// spaces is not a number.
func ParseID(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil
}

type passwdEntry struct {
	name     string
	uid, gid int
}

type groupEntry struct {
	name string
	gid  int
}

func eachLine(b []byte, fn func(f []string)) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		fn(strings.Split(l, ":"))
	}
}

func parsePasswd(b []byte) []passwdEntry {
	var out []passwdEntry
	eachLine(b, func(f []string) {
		if len(f) < 4 {
			return
		}
		uid, ok1 := ParseID(f[2])
		gid, ok2 := ParseID(f[3])
		if ok1 && ok2 {
			out = append(out, passwdEntry{f[0], uid, gid})
		}
	})
	return out
}

func parseGroup(b []byte) []groupEntry {
	var out []groupEntry
	eachLine(b, func(f []string) {
		if len(f) < 3 {
			return
		}
		if gid, ok := ParseID(f[2]); ok {
			out = append(out, groupEntry{f[0], gid})
		}
	})
	return out
}

// ExecUser resolves a Docker "user[:group]" string against passwd and group
// file contents, like the daemon does at container start. A missing file is an
// empty one. An unknown name, or a negative id, is an error.
func ExecUser(user string, passwd, group []byte) (uid, gid int, err error) {
	uArg, gArg, hasGroup := strings.Cut(user, ":")
	var matched *passwdEntry
	pw := parsePasswd(passwd)
	for i := range pw {
		if pw[i].name == uArg || strconv.Itoa(pw[i].uid) == uArg {
			matched = &pw[i]
			break
		}
	}
	if matched != nil {
		uid, gid = matched.uid, matched.gid
	} else {
		n, ok := ParseID(uArg)
		if !ok {
			return 0, 0, fmt.Errorf("user %q does not exist in the image's /etc/passwd", uArg)
		}
		uid = n // gid stays 0, as in Docker
	}
	if hasGroup {
		found := false
		for _, g := range parseGroup(group) {
			if g.name == gArg || strconv.Itoa(g.gid) == gArg {
				gid, found = g.gid, true
				break
			}
		}
		if !found {
			n, ok := ParseID(gArg)
			if !ok {
				return 0, 0, fmt.Errorf("group %q does not exist in the image's /etc/group", gArg)
			}
			gid = n
		}
	}
	if uid < 0 || gid < 0 {
		return 0, 0, fmt.Errorf("user %q resolves to a negative id (%d:%d)", user, uid, gid)
	}
	return uid, gid, nil
}

package backup

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// memMove is an in-memory bucket: key to object.
type memMove struct {
	objs    map[string]ObjectInfo
	copies  []string
	corrupt bool // a copy comes out one byte short
	deleted int
}

func (m *memMove) List(_ context.Context, prefix string, _ int) ([]string, error) {
	var out []string
	for k := range m.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}
func (m *memMove) Head(_ context.Context, key string) (ObjectInfo, error) {
	o, ok := m.objs[key]
	if !ok {
		return ObjectInfo{}, ErrNotFound
	}
	return o, nil
}
func (m *memMove) Copy(_ context.Context, from, to string) error {
	o := m.objs[from]
	if m.corrupt {
		o.Size--
	}
	m.objs[to] = o
	m.copies = append(m.copies, from+" -> "+to)
	return nil
}

func TestCopyAllCopiesVerifiesAndNeverDeletes(t *testing.T) {
	m := &memMove{objs: map[string]ObjectInfo{
		"src/proj/db/a.age":    {Size: 10, ETag: "aaa"},
		"src/proj/db/b.age":    {Size: 20, ETag: "bbb-3"}, // multipart: size only
		"src/.hidden-test/x":   {Size: 1, ETag: "ccc"},
		"other/untouched":      {Size: 5, ETag: "ddd"},
		"modulo/proj/db/a.age": {Size: 10, ETag: "aaa"}, // already copied and equal: skipped
	}}
	copied, skipped, err := copyAll(context.Background(), m, "src/", "modulo/")
	if err != nil || copied != 2 || skipped != 1 {
		t.Fatalf("copied %d skipped %d err %v", copied, skipped, err)
	}
	for _, k := range []string{"modulo/proj/db/b.age", "modulo/.hidden-test/x"} {
		if _, ok := m.objs[k]; !ok {
			t.Errorf("%s was not copied", k)
		}
	}
	if len(m.objs) != 7 || m.deleted != 0 {
		t.Fatalf("objects %d (the originals and 'other/' must stay)", len(m.objs))
	}
	if _, ok := m.objs["modulo/untouched"]; ok {
		t.Fatal("an object outside the prefix was copied")
	}
	// A second run copies nothing.
	m.copies = nil
	if c, s, err := copyAll(context.Background(), m, "src/", "modulo/"); err != nil || c != 0 || s != 3 || len(m.copies) != 0 {
		t.Fatalf("second run: %d %d %v %v", c, s, err, m.copies)
	}
}

func TestCopyAllStopsOnADifferentCopy(t *testing.T) {
	m := &memMove{corrupt: true, objs: map[string]ObjectInfo{"src/a": {Size: 10, ETag: "x"}}}
	_, _, err := copyAll(context.Background(), m, "src/", "modulo/")
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestCopyAllRefusesADifferingObjectAtTheDestination(t *testing.T) {
	m := &memMove{objs: map[string]ObjectInfo{
		"src/a":    {Size: 10, ETag: "x"},
		"src/b":    {Size: 20, ETag: "y"},
		"modulo/b": {Size: 99, ETag: "other"}, // not the same as old/b
	}}
	_, _, err := copyAll(context.Background(), m, "src/", "modulo/")
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
	if len(m.copies) != 0 || m.objs["modulo/b"].Size != 99 {
		t.Fatalf("something was written: %v %v", m.copies, m.objs["modulo/b"])
	}
}

func TestSameObjectEtagRule(t *testing.T) {
	cases := []struct {
		a, b ObjectInfo
		want bool
	}{
		{ObjectInfo{1, "x"}, ObjectInfo{1, "x"}, true},
		{ObjectInfo{1, "x"}, ObjectInfo{1, "y"}, false},
		{ObjectInfo{1, "x-2"}, ObjectInfo{1, "y"}, true}, // multipart source: size only
		{ObjectInfo{1, "x-2"}, ObjectInfo{2, "y"}, false},
	}
	for i, c := range cases {
		if got := sameObject(c.a, c.b); got != c.want {
			t.Errorf("case %d: %v", i, got)
		}
	}
}

func TestValidPrefix(t *testing.T) {
	for p, want := range map[string]bool{"modulo/": true, "a/b/": true, "src": false, "/x/": false, "a//b/": false, "../x/": false, "a b/": false, "": false} {
		if ValidPrefix(p) != want {
			t.Errorf("%q: want %v", p, want)
		}
	}
}

func TestPrefixMoveRefusesBadInput(t *testing.T) {
	s := &Service{}
	admin := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	// No requester: refused before anything else.
	good, _ := json.Marshal(contracts.BackupPrefixMovePayload{Scope: contracts.BackupMoveSystem, ToPrefix: "modulo/"})
	if err := s.PrefixMove(context.Background(), db.Job{Payload: good}); err == nil || !queue.IsPermanent(err) || !strings.Contains(err.Error(), "requester") {
		t.Errorf("no requester: %v", err)
	}
	for name, p := range map[string]contracts.BackupPrefixMovePayload{
		"bad prefix": {Scope: contracts.BackupMoveSystem, ToPrefix: "../x/"},
		"bad scope":  {Scope: "everything", ToPrefix: "modulo/"},
		"bad id":     {Scope: contracts.BackupMoveProject, ProjectID: "nope", ToPrefix: "modulo/"},
	} {
		b, _ := json.Marshal(p)
		if err := s.PrefixMove(context.Background(), db.Job{Payload: b, RequestedBy: admin}); err == nil || !queue.IsPermanent(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.PrefixMove(context.Background(), db.Job{Payload: []byte("{"), RequestedBy: admin}); err == nil || !queue.IsPermanent(err) {
		t.Errorf("bad json: %v", err)
	}
}

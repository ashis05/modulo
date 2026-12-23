package dbmgr

import (
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// yml.go spells the key out; this keeps it and YmlProjectLockKey the same.
func TestYmlLockKeyMatchesEnsureFromSpec(t *testing.T) {
	src, err := os.ReadFile("yml.go")
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	prefix := strings.TrimSuffix(YmlProjectLockKey(id), id.String())
	if !strings.Contains(string(src), `"`+prefix+`"+app.ProjectID.String()`) {
		t.Fatalf("yml.go no longer takes the %q lock", prefix)
	}
}

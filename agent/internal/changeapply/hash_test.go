package changeapply

import (
	"encoding/json"
	"os"
	"testing"
)

func TestRequestHashSharedVector(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/testdata/change_request_hash.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]string
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) == 0 {
		t.Fatalf("vector: %v", err)
	}
	for _, r := range rows {
		if got := RequestHash(r["kind"], r["project_id"], r["app_id"], r["commit_sha"], r["source_deployment_id"]); got != r["hash"] {
			t.Errorf("%v: hash %s", r, got)
		}
	}
}

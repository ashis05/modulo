package dbq

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

// contracts/testdata/batch_wire.json holds what the panel API sends for the grid's Apply
// (written by panel/tests/batch-wire.test.ts). Each input must get through the helper's
// strict decode (unknown fields refused), validate and BatchProblem, exactly as in Main.
func TestBatchWireFromThePanel(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/testdata/batch_wire.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) < 10 {
		t.Fatalf("golden file: %v (%d cases)", err, len(cases))
	}
	for _, c := range cases {
		var in contracts.DbRequestInput
		dec := json.NewDecoder(bytes.NewReader(c.Input))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			t.Errorf("%s: the contract does not read the panel's input: %v", c.Name, err)
			continue
		}
		if msg := BatchProblem(&in); msg != "" {
			t.Errorf("%s: BatchProblem: %s", c.Name, msg)
		}
		// the whole helper request, through Main's own decode and validate
		req := contracts.DbqRequest{Engine: "postgres", Host: "db", Port: 5432, Database: "app", User: "modulo_rw", Password: "pw", Mode: "write", Input: in, DeadlineMS: 30000}
		wire, _ := json.Marshal(req)
		var back contracts.DbqRequest
		d2 := json.NewDecoder(bytes.NewReader(wire))
		d2.DisallowUnknownFields()
		if err := d2.Decode(&back); err != nil {
			t.Errorf("%s: helper decode: %v", c.Name, err)
		} else if msg := validate(&back); msg != "" {
			t.Errorf("%s: validate: %s", c.Name, msg)
		}
		for _, b := range in.Batch {
			if strings.Contains(b.SQL, "'") {
				t.Errorf("%s: a value is in the SQL text", c.Name)
			}
		}
	}
}

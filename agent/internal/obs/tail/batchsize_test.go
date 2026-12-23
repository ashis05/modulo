package tail

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

// 50 lines of 4 KB of control characters are about 1.2 MB as JSON; the panel
// takes 1 MiB. The batch is split by its encoded size, in order, nothing lost.
func TestBatchOfControlCharactersIsSplitBySize(t *testing.T) {
	var lines []contracts.ObsLogLine
	for i := 0; i < 50; i++ {
		text := fmt.Sprintf("%02d", i) + strings.Repeat("\x01", contracts.ObsLineMaxBytes-2)
		lines = append(lines, contracts.ObsLogLine{TS: "2026-12-09T10:00:00.000000001Z", Stream: "stdout", Text: text, Deployment: "aaaaaaaa"})
	}
	whole, _ := json.Marshal(contracts.ObsTailBatch{Lines: lines})
	if len(whole) <= 1<<20 {
		t.Fatalf("the test needs a batch over 1 MiB, got %d", len(whole))
	}
	var sent []contracts.ObsLogLine
	batches := 0
	rest := lines
	for len(rest) > 0 {
		var fit []contracts.ObsLogLine
		fit, rest = fitBatch(rest, maxBatchBody)
		body, _ := json.Marshal(contracts.ObsTailBatch{Seq: batches, Lines: fit, Marks: []contracts.ObsMark{{Kind: "skipped", Count: 9, Text: "skipped 9 lines"}}})
		if len(body) > 1<<20 {
			t.Fatalf("batch %d is %d bytes: over the panel's limit", batches, len(body))
		}
		if len(fit) == 0 {
			t.Fatal("no progress")
		}
		sent = append(sent, fit...)
		batches++
	}
	if batches < 2 || len(sent) != 50 {
		t.Fatalf("%d batches, %d lines", batches, len(sent))
	}
	for i, l := range sent {
		if !strings.HasPrefix(l.Text, fmt.Sprintf("%02d", i)) {
			t.Fatalf("order broken at %d", i)
		}
	}
}

func TestNormalBatchesAreNotSplit(t *testing.T) {
	var lines []contracts.ObsLogLine
	for i := 0; i < 50; i++ {
		lines = append(lines, contracts.ObsLogLine{Text: strings.Repeat("x", 4096)})
	}
	fit, rest := fitBatch(lines, maxBatchBody)
	if len(fit) != 50 || len(rest) != 0 {
		t.Fatalf("%d %d", len(fit), len(rest))
	}
	// Even the worst case for ONE line fits: a single line is never refused.
	one, rest := fitBatch(lines[:1], 10)
	if len(one) != 1 || len(rest) != 0 {
		t.Fatal("a single line must always be taken")
	}
}

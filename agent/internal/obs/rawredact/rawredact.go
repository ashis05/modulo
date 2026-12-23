// Package rawredact turns one raw Docker log line into text that may be shown:
// the whole line is redacted FIRST and cut to 4 KB afterwards. The live tail and
// the crash watcher both use it, so neither can show half of a secret.
//
// A raw line reaches here whole (dockerx joins Docker's 16 KB parts) up to
// dockerx.LogLineRawMax (256 KB). Only a longer line is cut before redaction
// (dockerx sets Truncated). A value could sit exactly across that raw cut, where
// no redaction can match it. Two defences:
//
//  1. the first part of a value that straddles the cut is dropped before
//     redaction (redact.TrimPartialSuffix, exact for every value to hide and its
//     encoded forms);
//  2. the cut is also kept out of view: after redaction the line is cut to 4 KB
//     from the START, so the end of the raw line is shown only if redaction
//     shrank the whole 256 KB to under 4 KB. Then the line is replaced by a
//     marker.
//
// Known gap: the first part of a token-shaped value (a JWT, a PEM block, a
// bearer header) at the raw cut is not recognised, and it can show only in a
// line over 256 KB that redaction shrank by more than 60 times.
package rawredact

import (
	"strings"

	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
)

// Line redacts text with r (a nil r still hides tokens) and cuts it to
// contracts.ObsLineMaxBytes. truncated says the raw text was itself cut.
func Line(r obs.Redactor, text string, truncated bool) string {
	if truncated {
		// A value that straddles the raw cut cannot be matched: drop its first part.
		if t, ok := r.(interface{ TrimPartialSuffix(string) string }); ok {
			text = t.TrimPartialSuffix(text)
		}
	}
	var out string
	if r == nil {
		out = (*redact.Redactor)(nil).Redact(text)
	} else {
		out = r.Redact(text)
	}
	if truncated && !strings.HasSuffix(out, redact.CutMarker) {
		// The raw cut is at the end of what is shown: hide the whole line.
		return redact.Marker + redact.CutMarker
	}
	return out
}

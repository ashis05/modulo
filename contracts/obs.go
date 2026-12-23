package contracts

import (
	"unicode"
	"unicode/utf8"
)

// Observability: job payloads, the sealed request and result bodies,
// limits and fixed error codes. The panel never talks to Loki, Prometheus or
// Docker; it writes an obs_requests row and a job, and the agent answers with a
// result sealed to a per-request key.

// Job types (jobs.type). The payload is ObsRequestPayload for all three.
const (
	// JobLogsQuery reads history (Loki) for one app or database.
	JobLogsQuery JobType = "logs_query"
	// JobMetricsQuery reads metrics (Prometheus) for one app or database.
	JobMetricsQuery JobType = "metrics_query"
	// JobLogsTail follows one container live and writes sealed batches until it ends.
	JobLogsTail JobType = "logs_tail"
)

// ObsRequestPayload is the only job payload for the three obs job types.
type ObsRequestPayload struct {
	RequestID string `json:"request_id"`
}

// ObsKind mirrors the CHECK on obs_requests.kind.
type ObsKind string

const (
	ObsKindLogs    ObsKind = "logs"
	ObsKindMetrics ObsKind = "metrics"
	ObsKindTail    ObsKind = "tail"
)

// JobType is the job type that runs a request of this kind.
func (k ObsKind) JobType() JobType {
	switch k {
	case ObsKindMetrics:
		return JobMetricsQuery
	case ObsKindTail:
		return JobLogsTail
	}
	return JobLogsQuery
}

// ObsTarget is what a request is about: an app or a managed database. A request
// row carries exactly one (CHECK on obs_requests).
type ObsTarget string

const (
	ObsTargetApp      ObsTarget = "app"
	ObsTargetDatabase ObsTarget = "database"
)

// ObsRequestStatus mirrors the CHECK on obs_requests.status.
type ObsRequestStatus string

const (
	ObsRequestQueued    ObsRequestStatus = "queued"
	ObsRequestRunning   ObsRequestStatus = "running"
	ObsRequestDone      ObsRequestStatus = "done"
	ObsRequestFailed    ObsRequestStatus = "failed"
	ObsRequestCancelled ObsRequestStatus = "cancelled"
	ObsRequestRefused   ObsRequestStatus = "refused"
	ObsRequestEnded     ObsRequestStatus = "ended"
)

// Fixed error codes for obs_requests.error_code (never a message, never text of
// a log line, a query or a backend's reply). Each matches ^[a-z_]{3,24}$.
const (
	ObsErrBackendUnavailable = "backend_unavailable" // Loki or Prometheus is down, slow or open-circuited
	ObsErrNotConfigured      = "not_configured"      // LOKI_URL / PROMETHEUS_URL unset
	ObsErrNotImplemented     = "not_implemented"     // the request type has no handler
	ObsErrTooLarge           = "too_large"
	ObsErrBadRequest         = "bad_request"
	ObsErrBusy               = "busy"
	ObsErrForbidden          = "forbidden"
	ObsErrTimeout            = "timeout"
	ObsErrExpired            = "expired"
	ObsErrInterrupted        = "interrupted"
	ObsErrAgentRestart       = "agent_restart"
	ObsErrNoContainer        = "no_container"
	ObsErrTailLimit          = "tail_limit"
	ObsErrRedactionFailed    = "redaction_failed" // the values to hide could not be loaded or opened; no line was returned
	ObsErrInternal           = "internal"         // an unexpected failure in the agent (never any detail)
)

// History and metric ranges. A history request carries either Range or From and To.
var (
	ObsLogRanges    = []string{"15m", "1h", "6h", "24h", "7d", "30d"}
	ObsMetricRanges = []string{"1h", "24h", "7d"}
)

// Limits. The panel and the agent both enforce them; the tail counts are also
// enforced by the obs_tail_limits trigger in migration 00006 (a test compares).
const (
	ObsSearchMaxChars = 200
	ObsPageLines      = 500     // visible lines a history page returns at most
	ObsResultMaxBytes = 1 << 20 // after redaction
	ObsLineMaxBytes   = 4 << 10 // a longer line is cut, after redaction
	ObsScanMaxLines   = 40_000  // raw lines one history request may scan (a count, never bytes)
	ObsScanMaxSeconds = 12      // wall-clock budget of one history request's scan
	ObsLokiPageLines  = 2000    // lines asked of Loki per call (its own cap is 5000)
	ObsMaxPointsAtMax = 400     // points in one metric series
	ObsTailPerUser    = 3       // open live tails
	ObsTailPerTarget  = 5       // per app or database
	ObsTailTotal      = 10      // on the platform
	ObsTailMaxMinutes = 30      // one tail's lifetime
	ObsTailStaleSecs  = 30      // the agent ends a tail this long after the panel stopped bumping last_seen_at
	ObsCrashLines     = 20      // redacted lines kept with a crash (4 KB at most)
	ObsCrashKeepDays  = 30      // last_lines are nulled after this; the facts stay 90 days
	ObsQueryTTLSecs   = 120     // obs_results expiry for a query
	ObsTailBatchTTL   = 60      // obs_results expiry for a tail batch
	ObsRequestsPerMin = 30      // per user
	ObsMinSecretChars = 4       // env values shorter than this are not redacted (same as deploy logs, secrets.minRedactLen)
)

// ValidObsSearch reports whether a search string is acceptable: 1 to 200
// characters and no control characters (no newline, tab or NUL). The same rule
// lives in panel/src/shared/obs.ts; contracts/testdata/obs-search.json holds
// the shared vectors.
func ValidObsSearch(s string) bool {
	n := utf8.RuneCountInString(s)
	if n < 1 || n > ObsSearchMaxChars || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ObsRequestInput is sealed to the agent's public key by the panel. Nothing in
// it is stored in plaintext. Search is matched by the AGENT over redacted lines;
// it is never put into a LogQL query.
type ObsRequestInput struct {
	ResultKey     string `json:"result_key"` // base64 X25519 public key; the agent seals every answer to it
	Range         string `json:"range,omitempty"`
	From          string `json:"from,omitempty"` // RFC 3339, with To instead of Range (the crash "show logs around this time" link)
	To            string `json:"to,omitempty"`
	Search        string `json:"search,omitempty"` // 1 to 200 characters, logs only
	CaseSensitive bool   `json:"case_sensitive,omitempty"`
	Stream        string `json:"stream,omitempty"` // "" | "stdout" | "stderr"
	Cursor        string `json:"cursor,omitempty"` // opaque, from a previous LogsResultBody
}

// ObsLogLine is one line, already redacted and cut to ObsLineMaxBytes.
type ObsLogLine struct {
	TS         string `json:"ts"`                   // RFC 3339 with nanoseconds
	Stream     string `json:"stream"`               // stdout | stderr; "" for history (Loki has no stream label)
	Text       string `json:"text"`                 // user data: only ever inside a sealed body
	Deployment string `json:"deployment,omitempty"` // short id of the deployment (apps); empty for databases
}

// ObsMark is a marker between lines or on a graph.
type ObsMark struct {
	TS         string `json:"ts"`
	Kind       string `json:"kind"` // deploy | crash | stopped | gap | skipped
	Text       string `json:"text,omitempty"`
	Deployment string `json:"deployment,omitempty"`
	Count      int    `json:"count,omitempty"` // skipped: how many lines
}

// ObsLogsResult is the sealed answer to a logs_query. Newest first. Every field
// is a function of the REDACTED text and the lines' timestamps only (so a search
// cannot be used to probe a redacted value).
type ObsLogsResult struct {
	Lines []ObsLogLine `json:"lines"`
	// Cursor continues older than the last line scanned. Empty: the range is exhausted.
	Cursor string `json:"cursor,omitempty"`
	// Truncated: the page filled (500 lines or 1 MiB) before the scan ended.
	Truncated bool `json:"truncated,omitempty"`
	// ScanLimited: the scan cap (40,000 lines or 12 s) ended the request before
	// the page filled or the range ended. ScannedTo is the oldest time looked at.
	ScanLimited   bool      `json:"scan_limited,omitempty"`
	ScannedTo     string    `json:"scanned_to,omitempty"`
	BehindSeconds *int      `json:"behind_seconds,omitempty"` // now minus the newest line; only when 5 s to 5 min
	NoContainer   bool      `json:"no_container,omitempty"`   // nothing ever ran in this range
	Marks         []ObsMark `json:"marks,omitempty"`
}

// ObsTailBatch is one sealed batch of a live tail (obs_results row `seq`).
type ObsTailBatch struct {
	Seq     int          `json:"seq"`
	Lines   []ObsLogLine `json:"lines,omitempty"`
	Marks   []ObsMark    `json:"marks,omitempty"`
	Skipped int          `json:"skipped,omitempty"` // lines dropped because the reader was slow
	Ended   string       `json:"ended,omitempty"`   // set on the last batch: an ObsErr* code or "cancelled"
}

// ObsSeries is one metric line. Missing samples are nil: gaps stay gaps.
type ObsSeries struct {
	Name   string     `json:"name"` // cpu | memory | net_in | net_out
	Unit   string     `json:"unit"` // cores | bytes | bytes_per_second
	Points []*float64 `json:"points"`
	Limit  *float64   `json:"limit,omitempty"`
	Peak   *float64   `json:"peak,omitempty"`
	Now    *float64   `json:"now,omitempty"`
}

// ObsMetricsResult is the sealed answer to a metrics_query.
type ObsMetricsResult struct {
	Start  int64       `json:"start"` // unix seconds
	Step   int         `json:"step"`  // seconds
	Series []ObsSeries `json:"series"`
	Marks  []ObsMark   `json:"marks,omitempty"`
	// Unavailable: Prometheus did not answer; Series is empty.
	Unavailable bool `json:"unavailable,omitempty"`
	NoContainer bool `json:"no_container,omitempty"`
}

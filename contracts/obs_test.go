package contracts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type searchVectors struct {
	Valid []struct {
		Input string `json:"input"`
		OK    bool   `json:"ok"`
	} `json:"valid"`
	Longest struct {
		Chars int  `json:"chars"`
		OK    bool `json:"ok"`
	} `json:"longest"`
	TooLong struct {
		Chars int  `json:"chars"`
		OK    bool `json:"ok"`
	} `json:"tooLong"`
}

func TestValidObsSearchVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "obs-search.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v searchVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	for _, c := range v.Valid {
		if got := ValidObsSearch(c.Input); got != c.OK {
			t.Errorf("ValidObsSearch(%q) = %v, want %v", c.Input, got, c.OK)
		}
	}
	if got := ValidObsSearch(strings.Repeat("é", v.Longest.Chars)); got != v.Longest.OK {
		t.Errorf("%d characters: %v", v.Longest.Chars, got)
	}
	if got := ValidObsSearch(strings.Repeat("é", v.TooLong.Chars)); got != v.TooLong.OK {
		t.Errorf("%d characters: %v", v.TooLong.Chars, got)
	}
	if ValidObsSearch(string([]byte{0xff, 'a'})) {
		t.Error("invalid UTF-8 must be refused")
	}
	if ObsSearchMaxChars != v.Longest.Chars || v.TooLong.Chars != ObsSearchMaxChars+1 {
		t.Error("the vectors and ObsSearchMaxChars disagree")
	}
}

// The tail limits in Go must equal the numbers in migration 00006's trigger.
func TestObsLimitsMatchMigration(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "db", "migrations", "00006_observability.sql"))
	if err != nil {
		t.Fatal(err)
	}
	sql := string(b)
	num := func(re string) int {
		m := regexp.MustCompile(re).FindStringSubmatch(sql)
		if m == nil {
			t.Fatalf("pattern %q not found in 00006", re)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	for name, c := range map[string][2]int{
		"per user":   {num(`user_id = NEW\.user_id\) >= (\d+)`), ObsTailPerUser},
		"per target": {num(`database_id IS NOT DISTINCT FROM NEW\.database_id\) >= (\d+)`), ObsTailPerTarget},
		"total":      {num(`status IN \('queued', 'running'\)\) >= (\d+)`), ObsTailTotal},
		"last_lines": {num(`octet_length\(last_lines\) <= (\d+)`), 4096},
		"keep rows":  {num(`OFFSET (\d+)\)`), 200},
	} {
		if c[0] != c[1] {
			t.Errorf("%s: migration %d, contracts %d", name, c[0], c[1])
		}
	}
}

func TestObsErrorCodesFitTheColumn(t *testing.T) {
	re := regexp.MustCompile(`^[a-z_]{3,24}$`)
	for _, c := range []string{
		ObsErrBackendUnavailable, ObsErrNotConfigured, ObsErrNotImplemented, ObsErrTooLarge, ObsErrBadRequest,
		ObsErrBusy, ObsErrForbidden, ObsErrTimeout, ObsErrExpired, ObsErrInterrupted, ObsErrAgentRestart,
		ObsErrNoContainer, ObsErrTailLimit, ObsErrRedactionFailed, ObsErrInternal,
	} {
		if !re.MatchString(c) {
			t.Errorf("error code %q does not fit obs_requests.error_code", c)
		}
	}
}

func TestObsKindJobType(t *testing.T) {
	for k, want := range map[ObsKind]JobType{ObsKindLogs: JobLogsQuery, ObsKindMetrics: JobMetricsQuery, ObsKindTail: JobLogsTail} {
		if got := k.JobType(); got != want {
			t.Errorf("%s -> %s, want %s", k, got, want)
		}
	}
}

package contracts

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func readMigration24(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "db", "migrations", "00024_crates.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(b), "-- +goose Down")
	return up
}

// The Go limit constants must equal the numbers in migration 00024's limits triggers
// and column CHECKs. A change on one side only fails here.
func TestCrateLimitsMatchMigration(t *testing.T) {
	sql := readMigration24(t)
	num := func(re string) int {
		m := regexp.MustCompile(re).FindStringSubmatch(sql)
		if m == nil {
			t.Fatalf("pattern %q not found in 00024", re)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	for name, c := range map[string][2]int{
		"per project":       {num(`WHERE project_id = NEW.project_id\) >= (\d+) THEN\s+RAISE EXCEPTION 'crate limit per project`), MaxCratesPerProject},
		"platform":          {num(`FROM buckets\) >= (\d+)`), MaxCratesPlatform},
		"budget (insert)":   {num(`FROM buckets\) \+ NEW.quota_mb > (\d+)`), CratePlatformBudgetMB},
		"budget (update)":   {num(`WHERE id <> NEW.id\) \+ NEW.quota_mb > (\d+)`), CratePlatformBudgetMB},
		"quota min":         {num(`quota_mb\s+integer\s+NOT NULL DEFAULT \d+ CHECK \(quota_mb BETWEEN (\d+) AND \d+\)`), CrateQuotaMinMB},
		"quota max":         {num(`quota_mb\s+integer\s+NOT NULL DEFAULT \d+ CHECK \(quota_mb BETWEEN \d+ AND (\d+)\)`), CrateQuotaMaxMB},
		"quota default":     {num(`quota_mb\s+integer\s+NOT NULL DEFAULT (\d+) CHECK`), CrateQuotaDefaultMB},
		"max objects":       {num(`max_objects\s+integer\s+CHECK \(max_objects BETWEEN 1 AND (\d+)\)`), CrateMaxObjects},
		"links per project": {num(`FROM bucket_links WHERE project_id = NEW.project_id\) >= (\d+)`), MaxCrateLinksPerProject},
	} {
		if c[0] != c[1] {
			t.Errorf("%s: migration %d, contracts %d", name, c[0], c[1])
		}
	}
	if CratePlatformBudgetMB != 25*1024 {
		t.Errorf("the platform crate budget is 25 GB, got %d MB", CratePlatformBudgetMB)
	}
	if CrateQuotaDefaultMB < CrateQuotaMinMB || CrateQuotaDefaultMB > CrateQuotaMaxMB {
		t.Error("default quota outside the column CHECK")
	}
}

// The six generated names the SQL triggers check must be the six the agent injects.
func TestCrateEnvSuffixesMatchMigration(t *testing.T) {
	sql := readMigration24(t)
	re := regexp.MustCompile(`ARRAY\[((?:'[A-Z_]+',? ?)+)\]`)
	all := re.FindAllStringSubmatch(sql, -1)
	if len(all) != 3 {
		t.Fatalf("want the suffix list in 3 trigger functions, found %d", len(all))
	}
	for _, m := range all {
		var got []string
		for _, s := range strings.Split(m[1], ",") {
			got = append(got, strings.Trim(strings.TrimSpace(s), "'"))
		}
		if strings.Join(got, ",") != strings.Join(CrateEnvSuffixes, ",") {
			t.Errorf("SQL suffixes %v, contracts %v", got, CrateEnvSuffixes)
		}
	}
	names := CrateEnvNames(CrateDefaultEnvPrefix)
	want := "S3_ENDPOINT S3_REGION S3_BUCKET S3_ACCESS_KEY_ID S3_SECRET_ACCESS_KEY S3_FORCE_PATH_STYLE"
	if strings.Join(names, " ") != want {
		t.Errorf("default names = %v", names)
	}
}

func TestCratePatternsMatchMigration(t *testing.T) {
	sql := readMigration24(t)
	for _, p := range []string{CrateSlugPattern, CrateEnvPrefixPattern} {
		if !strings.Contains(sql, "'"+p+"'") {
			t.Errorf("pattern %s not in migration 00024", p)
		}
	}
	slug := regexp.MustCompile(CrateSlugPattern)
	for s, ok := range map[string]bool{"uploads": true, "a": true, "a-b": true, "1a": false, "A": false, "a-": false, strings.Repeat("a", 30): true, strings.Repeat("a", 31): false} {
		if slug.MatchString(s) != ok {
			t.Errorf("slug %q: want %v", s, ok)
		}
	}
	prefix := regexp.MustCompile(CrateEnvPrefixPattern)
	for s, ok := range map[string]bool{"S3_": true, "UPLOADS_S3_": true, "s3_": false, "S3": false, "_S3_": false, "3S_": false, "A" + strings.Repeat("B", 23) + "_": true, "A" + strings.Repeat("B", 25) + "_": false} {
		if prefix.MatchString(s) != ok {
			t.Errorf("prefix %q: want %v", s, ok)
		}
	}
	if !prefix.MatchString(CrateDefaultEnvPrefix) {
		t.Error("the default prefix must match the prefix pattern")
	}
	if !regexp.MustCompile(CrateGarageKeyIDPattern).MatchString("GK" + strings.Repeat("a", 24)) {
		t.Error("key id pattern")
	}
	if !regexp.MustCompile(CrateGarageSecretPattern).MatchString(strings.Repeat("0", 64)) {
		t.Error("secret pattern")
	}
}

func TestCrateOpsMatchMigration(t *testing.T) {
	sql := readMigration24(t)
	m := regexp.MustCompile(`\(mode = 'write'\) = \(op IN \(([^)]*)\)\)`).FindStringSubmatch(sql)
	if m == nil {
		t.Fatal("crate_requests_mode_matches_op not found")
	}
	opList := regexp.MustCompile(`op\s+text\s+NOT NULL CHECK \(op IN \(([^)]*)\)\)`).FindStringSubmatch(sql)
	if opList == nil {
		t.Fatal("crate_requests.op CHECK not found")
	}
	if len(CrateOps) != strings.Count(opList[1], "'")/2 {
		t.Errorf("CrateOps has %d ops, the CHECK lists %d", len(CrateOps), strings.Count(opList[1], "'")/2)
	}
	for _, op := range CrateOps {
		if !strings.Contains(opList[1], "'"+string(op)+"'") {
			t.Errorf("%s is not in the op CHECK", op)
		}
		inSQL := strings.Contains(m[1], "'"+string(op)+"'")
		if inSQL != op.IsWrite() {
			t.Errorf("%s: IsWrite %v, SQL %v", op, op.IsWrite(), inSQL)
		}
	}
}

func TestCrateStatusesMatchMigration(t *testing.T) {
	sql := readMigration24(t)
	for table, c := range map[string]struct {
		re   string
		want []string
	}{
		"buckets.status":        {`status\s+text\s+NOT NULL DEFAULT 'creating'\s+CHECK \(status IN \(([^)]*)\)\)`, []string{string(CrateCreating), string(CrateReady), string(CrateError), string(CrateDeleting)}},
		"bucket_links.status":   {`status\s+text\s+NOT NULL DEFAULT 'pending'\s+CHECK \(status IN \(([^)]*)\)\)`, []string{string(CrateLinkPending), string(CrateLinkReady), string(CrateLinkRevoking), string(CrateLinkFailed)}},
		"crate_requests.status": {`status\s+text\s+NOT NULL DEFAULT 'queued'\s+CHECK \(status IN \(([^)]*)\)\)`, []string{string(CrateRequestQueued), string(CrateRequestRunning), string(CrateRequestDone), string(CrateRequestFailed), string(CrateRequestCancelled), string(CrateRequestRefused)}},
		"buckets.created_via":   {`created_via\s+text\s+NOT NULL DEFAULT 'panel' CHECK \(created_via IN \(([^)]*)\)\)`, []string{string(CrateViaPanel), string(CrateViaModuloYml)}},
	} {
		m := regexp.MustCompile(c.re).FindStringSubmatch(sql)
		if m == nil {
			t.Errorf("%s: CHECK not found", table)
			continue
		}
		var got []string
		for _, s := range strings.Split(m[1], ",") {
			got = append(got, strings.Trim(strings.TrimSpace(s), "'"))
		}
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: SQL %v, contracts %v", table, got, c.want)
		}
	}
}

// ManagedFields (Go) must list exactly what apps_managed_fields_known (SQL) accepts.
func TestManagedFieldsMatchMigration(t *testing.T) {
	sql := readMigration24(t)
	m := regexp.MustCompile(`apps_managed_fields_known CHECK \(\s*managed_fields <@ ARRAY\[([^\]]*)\]`).FindStringSubmatch(sql)
	if m == nil {
		t.Fatal("apps_managed_fields_known not found in 00024")
	}
	var got []string
	for _, s := range strings.Split(m[1], ",") {
		got = append(got, strings.Trim(strings.TrimSpace(s), "'"))
	}
	if strings.Join(got, ",") != strings.Join(ManagedFields, ",") {
		t.Errorf("SQL %v, contracts.ManagedFields %v", got, ManagedFields)
	}
	if ManagedFields[len(ManagedFields)-1] != FieldCrates || FieldCrates != "crates" {
		t.Error("crates comes last, after rollback")
	}
}

// Every code a failure can carry must fit the error_code column CHECK.
func TestCrateErrorCodesFitColumn(t *testing.T) {
	re := regexp.MustCompile(`^[a-z_]{3,24}$`)
	for _, c := range []string{
		CrateErrGarageUnavailable, CrateErrQuotaExceeded, CrateErrNotReady, CrateErrTooLarge, CrateErrBadKey,
		CrateErrBadRequest, CrateErrForbidden, CrateErrRefused, CrateErrTimeout, CrateErrBusy,
		CrateErrInterrupted, CrateErrNotFound, CrateErrNeedsConfirm, CrateErrLowDisk, CrateErrNoPreview,
	} {
		if !re.MatchString(c) {
			t.Errorf("error code %q does not fit crate_requests.error_code", c)
		}
	}
}

// s3 is a reserved app slug in the database as well.
func TestS3IsReservedInMigration(t *testing.T) {
	if !strings.Contains(readMigration24(t), "'api', 's3')") {
		t.Error("apps_slug_check must list s3")
	}
	if CrateHostLabel != "s3" {
		t.Error("the S3 host label is s3")
	}
}

func TestCrateJobTypesAreAllListed(t *testing.T) {
	if len(CrateJobTypes) != 9 {
		t.Fatalf("want 9 crate job types, got %d", len(CrateJobTypes))
	}
	seen := map[JobType]bool{}
	for _, j := range CrateJobTypes {
		if seen[j] || !strings.HasPrefix(string(j), "crate_") {
			t.Errorf("bad or repeated job type %q", j)
		}
		seen[j] = true
	}
}

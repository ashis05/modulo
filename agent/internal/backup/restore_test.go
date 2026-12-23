package backup

import (
	"github.com/ashis05/modulo/contracts"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The scratch name must satisfy the databases.slug CHECK for any source slug.
func TestScratchSlug(t *testing.T) {
	re := regexp.MustCompile(`^[a-z]([a-z0-9-]{0,28}[a-z0-9])?$`)
	id := uuid.MustParse("0190a3f2-1111-7222-8333-444455556666")
	for _, base := range []string{"main", "a", "main-pg", "abcdefghijklmnopqrstuvwxyz1234", "abcdefghijkl-mnopqrstuvwxyz123", "abcdefghijkl-", "x-"} {
		got := ScratchSlug(base, id)
		if !re.MatchString(got) || strings.Contains(got, "--") || strings.HasPrefix(got, "modulo-") || len(got) > 30 {
			t.Errorf("ScratchSlug(%q) = %q", base, got)
		}
		if !strings.HasSuffix(got, "-restore-"+"55556666") {
			t.Errorf("ScratchSlug(%q) = %q has the wrong suffix", base, got)
		}
	}
}

// Only failures that can come out differently on a second try are retried.
func TestRetryableRestoreCode(t *testing.T) {
	for code, want := range map[string]bool{
		contracts.BackupErrScratchFailed: true, contracts.BackupErrRestoreFailed: true,
		contracts.BackupErrInternal: true, contracts.BackupErrEndpointUnreachable: true,
		contracts.BackupErrKeyMismatch: false, contracts.BackupErrKeyInvalid: false, contracts.BackupErrCorrupt: false,
		contracts.BackupErrObjectMissing: false, contracts.BackupErrUnsupported: false, contracts.BackupErrLimitReached: false,
		contracts.BackupErrTimeout: false, contracts.BackupErrInterrupted: false, contracts.DbErrForbidden: false,
		contracts.BackupErrKeyExpired: false, contracts.BackupErrBusy: false, "same_not_available": false,
	} {
		if got := retryableRestoreCode(code); got != want {
			t.Errorf("retryableRestoreCode(%q) = %v, want %v", code, got, want)
		}
	}
}

// A database is the scratch database of a request only if it carries that
// request's own name suffix.
func TestIsScratchSlugOf(t *testing.T) {
	a := uuid.MustParse("0190a3f2-1111-7222-8333-444455556666")
	b := uuid.MustParse("0190a3f2-1111-7222-8333-444455557777")
	if !isScratchSlugOf(ScratchSlug("main-pg", a), a) {
		t.Error("a request's own scratch name was not recognised")
	}
	for _, slug := range []string{"main-pg", "main-pg-restore-55557777", "restore-55556666", ScratchSlug("main-pg", b)} {
		if isScratchSlugOf(slug, a) {
			t.Errorf("%q matched another request's scratch name", slug)
		}
	}
}

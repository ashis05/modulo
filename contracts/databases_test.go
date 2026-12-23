package contracts

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// The Go limit constants must equal the numbers in migration 00005's limits trigger
// and column CHECKs. A change on one side only fails here.
func TestLimitsMatchMigration(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "db", "migrations", "00005_databases.sql"))
	if err != nil {
		t.Fatal(err)
	}
	sql := string(b)
	num := func(re string) int {
		m := regexp.MustCompile(re).FindStringSubmatch(sql)
		if m == nil {
			t.Fatalf("pattern %q not found in 00005", re)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	for name, c := range map[string][2]int{
		"per project": {num(`WHERE project_id = NEW.project_id\) >= (\d+)`), MaxDatabasesPerProject},
		"platform":    {num(`FROM databases\) >= (\d+)`), MaxDatabasesPlatform},
		"disk":        {num(`NEW.disk_quota_mb > (\d+)`), DatabaseDiskBudgetMB},
		"memory":      {num(`NEW.memory_mb > (\d+)`), DatabaseMemoryBudgetMB},
		"disk check":  {num(`disk_quota_mb\s+integer\s+NOT NULL CHECK \(disk_quota_mb BETWEEN \d+ AND (\d+)\)`), DatabaseDiskBudgetMB},
	} {
		if c[0] != c[1] {
			t.Errorf("%s: migration %d, contracts %d", name, c[0], c[1])
		}
	}
	for _, d := range []DatabaseDefaults{PostgresDefaults, RedisDefaults} {
		if d.MemoryMB < 64 || d.MemoryMB > 2048 || d.CPUMillis < 100 || d.CPUMillis > 2000 || d.DiskQuotaMB < 128 || d.DiskQuotaMB > DatabaseDiskBudgetMB {
			t.Errorf("defaults %+v violate the column CHECKs", d)
		}
	}
}

func TestDbOpWriteMatchesMigration(t *testing.T) {
	b, _ := os.ReadFile(filepath.Join("..", "db", "migrations", "00005_databases.sql"))
	m := regexp.MustCompile(`\(mode = 'write'\) = \(op IN \(([^)]*)\)\)`).FindStringSubmatch(string(b))
	if m == nil {
		t.Fatal("db_requests_mode_matches_op not found")
	}
	for _, op := range []DbOp{DbOpPgSchema, DbOpPgRows, DbOpPgCount, DbOpPgQuery, DbOpPgExec, DbOpRedisScan, DbOpRedisKey, DbOpRedisDel, DbOpRedisExpire} {
		inSQL := regexp.MustCompile(`'` + regexp.QuoteMeta(string(op)) + `'`).MatchString(m[1])
		if inSQL != op.IsWrite() {
			t.Errorf("%s: IsWrite %v, SQL %v", op, op.IsWrite(), inSQL)
		}
	}
}

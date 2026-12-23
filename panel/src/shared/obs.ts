// Observability: ranges, limits and the search rule, shared by the
// panel's API and screens. The Go side is contracts/obs.go; panel/tests/obs.test.ts
// and contracts/obs_test.go both run contracts/testdata/obs-search.json, and the
// numbers below are checked against the Go constants by the same tests.

export const LOG_RANGES = ["15m", "1h", "6h", "24h", "7d", "30d"] as const;
export type LogRange = (typeof LOG_RANGES)[number];

export const METRIC_RANGES = ["1h", "24h", "7d"] as const;
export type MetricRange = (typeof METRIC_RANGES)[number];

export const LOG_RANGE_SECONDS: Record<LogRange, number> = {
  "15m": 15 * 60,
  "1h": 3600,
  "6h": 6 * 3600,
  "24h": 86_400,
  "7d": 7 * 86_400,
  "30d": 30 * 86_400,
};

// Prometheus scrapes every 30 s, so a finer step would be invented data. The rate
// window is max(step, 90 s) so every window holds at least two samples. At most 400 points.
export const METRIC_STEPS: Record<
  MetricRange,
  { seconds: number; step: number; rateWindow: number }
> = {
  "1h": { seconds: 3600, step: 30, rateWindow: 90 },
  "24h": { seconds: 86_400, step: 300, rateWindow: 300 },
  "7d": { seconds: 7 * 86_400, step: 1800, rateWindow: 1800 },
};

export const SEARCH_MAX_CHARS = 200;
export const PAGE_LINES = 500;
export const RESULT_MAX_BYTES = 1 << 20;
export const SCAN_MAX_LINES = 40_000;
export const TAIL_PER_USER = 3;
export const TAIL_PER_TARGET = 5;
export const TAIL_TOTAL = 10;
export const TAIL_MAX_MINUTES = 30;
export const REQUESTS_PER_MINUTE = 30;
// Queries a user may have queued or running at once (a cancelled one does not count).
export const OPEN_LOGS_PER_USER = 2;
export const OPEN_METRICS_PER_USER = 3;

export type Stream = "" | "stdout" | "stderr";

// One search string is 1 to 200 characters with no control characters (no
// newline, tab, NUL, DEL or C1). It is matched by the agent over REDACTED lines
// and never becomes part of a Loki query.
export function validSearch(s: string): boolean {
  let n = 0;
  for (const ch of s) {
    const c = ch.codePointAt(0) as number;
    if (c < 0x20 || (c >= 0x7f && c <= 0x9f)) return false;
    n++;
    if (n > SEARCH_MAX_CHARS) return false;
  }
  return n >= 1;
}

import {
  capCutoff,
  describeAgent,
  overCap,
  SESSION_MAX_AGE_DAYS,
  SESSION_MAX_AGE_MS,
  SESSION_TTL,
} from "@server/sessions";
import { describe, expect, it } from "vitest";

describe("session lifetime constants", () => {
  it("are 7 days, a daily refresh and a 30-day cap", () => {
    expect(SESSION_TTL.expiresInSeconds).toBe(604_800);
    expect(SESSION_TTL.updateAgeSeconds).toBe(86_400);
    expect(SESSION_MAX_AGE_DAYS).toBe(30);
    expect(SESSION_MAX_AGE_MS).toBe(30 * 86_400_000);
  });
});

describe("the absolute cap", () => {
  const now = Date.UTC(2026, 11, 9);
  it("cuts off exactly 30 days back", () => {
    expect(capCutoff(now).getTime()).toBe(now - SESSION_MAX_AGE_MS);
  });
  it("is over only at or past the cut-off", () => {
    expect(overCap(new Date(now - SESSION_MAX_AGE_MS + 1), now)).toBe(false);
    expect(overCap(new Date(now - SESSION_MAX_AGE_MS), now)).toBe(true);
    expect(overCap(new Date(now - 40 * 86_400_000), now)).toBe(true);
    expect(overCap(new Date(now), now)).toBe(false);
  });
});

describe("describeAgent", () => {
  it("names the browser and system", () => {
    expect(
      describeAgent("Mozilla/5.0 (X11; Linux x86_64; rv:130.0) Gecko/20100101 Firefox/130.0"),
    ).toBe("Firefox on Linux");
    expect(
      describeAgent(
        "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36 Edg/126.0.0.0",
      ),
    ).toBe("Edge on Windows");
    expect(
      describeAgent(
        "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
      ),
    ).toBe("Chrome on macOS");
    expect(
      describeAgent(
        "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36",
      ),
    ).toBe("Chrome on Android");
  });
  it("falls back to something short, never the raw string", () => {
    expect(describeAgent(null)).toBe("Unknown browser");
    expect(describeAgent("")).toBe("Unknown browser");
    expect(describeAgent("weird-client/1.0")).toBe("Unknown browser");
  });
});

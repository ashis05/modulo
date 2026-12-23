import { readFileSync } from "node:fs";
import { join } from "node:path";
import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { BuildStatus } from "../src/web/components/Build";
import { ApiFailure, errorMessage } from "../src/web/lib/errors";

// The app's Builds page, with Start and Stop.

const web = join(__dirname, "../src/web");
const read = (f: string) => readFileSync(join(web, f), "utf8");
const html = (el: Parameters<typeof renderToStaticMarkup>[0]) =>
  renderToStaticMarkup(createElement(Tooltip.Provider, null, el));

describe("the status of a build being stopped", () => {
  it("says Stopping while a stop is pending, then the real status", () => {
    expect(html(createElement(BuildStatus, { status: "running", stopping: true }))).toContain(
      "Stopping",
    );
    expect(html(createElement(BuildStatus, { status: "queued", stopping: true }))).toContain(
      "Stopping",
    );
    // Once the agent has ended it, the real status wins even if the flag is still set.
    expect(html(createElement(BuildStatus, { status: "cancelled", stopping: true }))).toContain(
      "Cancelled",
    );
    expect(html(createElement(BuildStatus, { status: "running" }))).toContain("Building");
  });
});

describe("Builds page", () => {
  const src = read("routes/Builds.tsx");
  it("Start and Stop are gated by role, with the request wording for members", () => {
    expect(src).toContain('access.can("deploy.approve")');
    expect(src).toContain('"Start build", "Request build"');
    expect(src).toMatch(
      /<Gated allowed=\{approver\} needs=\{access\.needs\("deploy\.approve"\)\}>/,
    );
    expect(src).toContain("RequestedNotice");
  });
  it("Stop asks first, and only shows for queued or running builds", () => {
    expect(src).toContain("StopBuildDialog");
    expect(src).toContain("isActive(b.status)");
    expect(src).toContain("Stop build");
  });
  it("a 409 is handled kindly", () => {
    expect(src).toContain('"not_running"');
    expect(errorMessage(new ApiFailure(409, "not_running"))).toMatch(/already finished/);
  });
  it("the helper text says a build deploys when it succeeds", () => {
    expect(src).toContain("deploys it when it succeeds");
  });
  it("has no inline styles", () => {
    expect(src).not.toMatch(/style=\{\{/);
  });
});

describe("the build page", () => {
  const src = read("routes/BuildDetail.tsx");
  it("has a Stop behind the same confirm and shows a stopped build as such", () => {
    expect(src).toContain("StopBuildDialog");
    expect(src).toContain("Build stopped.");
    expect(src).toContain("b.cancelRequested");
  });
});

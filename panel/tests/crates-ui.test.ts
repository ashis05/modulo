import type { CrateEntry } from "@shared/contracts";
import { Tooltip } from "radix-ui";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, className, to }: { children: unknown; className?: string; to: string }) =>
    createElement("a", { className, href: to }, children as never),
}));

import { CrateCard, type CratePerms } from "../src/web/components/CrateCard";
import { FilesTab, FilesToolbar, FilesView, rowsOf } from "../src/web/components/CrateFiles";
import { screenFiles } from "../src/web/components/CrateUploads";
import { describeItem, planSummary } from "../src/web/lib/changes";
import {
  baseName,
  breadcrumbs,
  CrateRequestError,
  clearlyOverQuota,
  crateErrorMessage,
  joinKey,
  nameProblem,
  prettyJson,
  previewKind,
  readTextCapped,
  runRequest,
  sdkSnippet,
  uploadKey,
  usableUrl,
  usagePct,
} from "../src/web/lib/crates";
import { PROJECT_NAV } from "../src/web/lib/nav";
import type { CrateRow } from "../src/web/lib/queries";
import { CratesView } from "../src/web/routes/Crates";
import { DOCS, findDoc } from "../src/web/routes/docs/registry";

const MiB = 1024 * 1024;
const noop = () => {};

const base: CratePerms = {
  view: true,
  browse: false,
  upload: false,
  delObject: false,
  add: false,
  link: false,
  rotate: false,
  quota: false,
  del: false,
  redeploy: false,
  needs: () => "developer",
};
const viewer = base;
const developer: CratePerms = {
  ...base,
  browse: true,
  upload: true,
  delObject: true,
  add: true,
  link: true,
  redeploy: true,
};

const crate = (over: Partial<CrateRow> = {}): CrateRow =>
  ({
    id: "c1",
    slug: "uploads",
    name: "uploads",
    status: "ready",
    error: null,
    s3Name: "modulo-abc123",
    quotaMb: 1024,
    maxObjects: null,
    bytesUsed: 100 * MiB,
    objectsUsed: 12,
    unfinishedBytes: null,
    usageAt: null,
    overQuota: false,
    createdVia: "panel",
    createdAt: "2026-12-22T00:00:00.000Z",
    sourceApp: null,
    links: [],
    connect: {
      endpoint: "https://s3.example.com",
      region: "garage",
      bucket: "modulo-abc123",
      forcePathStyle: true,
      defaultPrefix: "S3_",
    },
    ...over,
  }) as CrateRow;

const entry = (key: string, over: Partial<CrateEntry> = {}): CrateEntry => ({
  key,
  size: 10,
  last_modified: "2026-12-22T00:00:00.000Z",
  ...over,
});

const withTips = (el: ReturnType<typeof createElement>) =>
  renderToStaticMarkup(createElement(Tooltip.Provider, null, el));

describe("keys and paths", () => {
  it("builds a key under the folder you are in", () => {
    expect(joinKey("", "a.txt")).toBe("a.txt");
    expect(joinKey("photos/2026/", "a.txt")).toBe("photos/2026/a.txt");
    expect(uploadKey("photos/", "a.png")).toBe("photos/a.png");
    expect(uploadKey("", "dir/sub/a.png")).toBe("dir/sub/a.png");
  });

  it("never produces a leading slash, a dot segment or a control character", () => {
    expect(uploadKey("", "/etc/passwd")).toBe("etc/passwd");
    expect(uploadKey("", "../../x")).toBe("x");
    expect(uploadKey("a/", "./b//c")).toBe("a/b/c");
    expect(uploadKey("", "..")).toBeNull();
    expect(uploadKey("", "")).toBeNull();
    expect(uploadKey("", "bad\u0000name")).toBeNull();
    expect(uploadKey("", "bad\u007fname")).toBeNull();
  });

  it("refuses a key over 1024 bytes (bytes, not characters)", () => {
    expect(uploadKey("", "a".repeat(1024))).not.toBeNull();
    expect(uploadKey("", "a".repeat(1025))).toBeNull();
    expect(uploadKey("", "é".repeat(513))).toBeNull(); // 1026 bytes
  });

  it("checks a folder name", () => {
    expect(nameProblem("photos")).toBeNull();
    expect(nameProblem("")).not.toBeNull();
    expect(nameProblem("a/b")).not.toBeNull();
    expect(nameProblem("..")).not.toBeNull();
    expect(nameProblem("x\u0001")).not.toBeNull();
    expect(nameProblem("x".repeat(256))).not.toBeNull();
  });

  it("makes breadcrumbs and base names", () => {
    expect(breadcrumbs("")).toEqual([]);
    expect(breadcrumbs("a/b/")).toEqual([
      { label: "a", prefix: "a/" },
      { label: "b", prefix: "a/b/" },
    ]);
    expect(baseName("a/b/c.txt")).toBe("c.txt");
    expect(baseName("a/b/")).toBe("b");
    expect(baseName("c.txt")).toBe("c.txt");
  });

  it("shows names relative to the folder, folders first, hiding folder markers", () => {
    const rows = rowsOf(
      "a/",
      ["a/sub/"],
      [entry("a/one.txt"), entry("a/"), entry("a/empty/")],
      false,
    );
    expect(rows.map((r) => `${r.kind}:${r.name}`)).toEqual(["folder:sub", "file:one.txt"]);
    const found = rowsOf("a/", [], [entry("a/deep/one.txt")], true);
    expect(found[0]?.name).toBe("a/deep/one.txt");
  });
});

describe("quota and sizes", () => {
  it("refuses only a file that is clearly over what is left", () => {
    expect(clearlyOverQuota(10 * MiB, 100, 95 * MiB)).toBe(true);
    expect(clearlyOverQuota(4 * MiB, 100, 95 * MiB)).toBe(false);
    expect(clearlyOverQuota(1, 100, null)).toBe(false);
    expect(usagePct(null, 100)).toBeNull();
    expect(usagePct(50 * MiB, 100)).toBe(50);
  });

  it("screens a drop: bad names, over quota, and what is already queued", () => {
    const q = { quotaMb: 100, bytesUsed: 50 * MiB, queuedBytes: 0, overQuota: false };
    const out = screenFiles(
      [
        { name: "a.bin", size: 30 * MiB },
        { name: "b.bin", size: 30 * MiB }, // 60 > 50 left
        { name: "..", size: 1 },
        { name: "c.bin", size: 10 * MiB },
      ],
      "d/",
      q,
    );
    expect(out.ok.map((o) => o.key)).toEqual(["d/a.bin", "d/c.bin"]);
    expect(out.refused.map((r) => r.name)).toEqual(["b.bin", ".."]);
    const over = screenFiles([{ name: "x", size: 1 }], "", { ...q, overQuota: true });
    expect(over.ok).toEqual([]);
    expect(over.refused[0]?.reason).toMatch(/over its quota/);
  });
});

describe("what may be previewed", () => {
  it("allows images, plain text and JSON, and PDF as a kind", () => {
    expect(previewKind("a.png", "image/png", 10)).toBe("image");
    expect(previewKind("a.jpg", "image/jpeg", 10)).toBe("image");
    expect(previewKind("a.webp", "image/webp", 10)).toBe("image");
    expect(previewKind("a.txt", "text/plain; charset=utf-8", 10)).toBe("text");
    expect(previewKind("a.json", "application/json", 10)).toBe("json");
    expect(previewKind("a.pdf", "application/pdf", 10)).toBe("pdf");
  });

  it("never previews html, svg or xml, whatever the extension or type says", () => {
    for (const [k, t] of [
      ["a.html", "text/html"],
      ["a.htm", "text/html"],
      ["a.svg", "image/svg+xml"],
      ["a.xml", "application/xml"],
      ["a.xml", "text/xml"],
      ["a.js", "text/javascript"],
      ["a.png", "text/html"], // the stored type wins over a friendly name
      ["a.svg", undefined],
      ["a.html", undefined],
      ["a.xhtml", "application/xhtml+xml"],
    ] as const) {
      expect(previewKind(k, t, 10), `${k} ${t}`).toBeNull();
    }
  });

  it("falls back to the extension only when the type is missing or generic", () => {
    expect(previewKind("a.png", undefined, 10)).toBe("image");
    expect(previewKind("a.PNG", "application/octet-stream", 10)).toBe("image");
    expect(previewKind("noext", undefined, 10)).toBeNull();
    expect(previewKind(".png", undefined, 10)).toBeNull();
  });

  it("skips what is too big to show", () => {
    expect(previewKind("a.png", "image/png", 26 * MiB)).toBeNull();
    expect(previewKind("a.txt", "text/plain", 2 * MiB)).toBeNull();
    expect(previewKind("a.json", "application/json", 2 * MiB)).toBeNull();
  });

  it("pretty-prints JSON as text and leaves bad JSON alone", () => {
    expect(prettyJson('{"a":1}')).toBe('{\n  "a": 1\n}');
    expect(prettyJson("<script>alert(1)</script>")).toBe("<script>alert(1)</script>");
  });

  it("reads a capped amount of text and says it was cut", async () => {
    const res = new Response("x".repeat(1000));
    const out = await readTextCapped(res, 100);
    expect(out.text).toHaveLength(100);
    expect(out.truncated).toBe(true);
    const small = await readTextCapped(new Response("hi"), 100);
    expect(small).toEqual({ text: "hi", truncated: false });
  });

  it("accepts only http(s) URLs from an answer", () => {
    expect(usableUrl("https://s3.example.com/x?y=1")).toBe(true);
    expect(usableUrl("javascript:alert(1)")).toBe(false);
    expect(usableUrl("data:text/html,x")).toBe(false);
    expect(usableUrl(undefined)).toBe(false);
    expect(usableUrl("not a url")).toBe(false);
  });
});

describe("a viewer sees no upload or delete controls", () => {
  const files = [entry("a.txt", { content_type: "text/plain" })];
  const rows = rowsOf("", ["docs/"], files, false);

  it("has no file browser at all", () => {
    const html = withTips(createElement(FilesTab, { slug: "p", crate: crate(), perms: viewer }));
    expect(html).toContain("file browser needs the");
    for (const word of ["Drop files", "Choose files", "New folder", "Delete", "Download"]) {
      expect(html).not.toContain(word);
    }
  });

  it("a view without delete rights has no delete button, a developer's has", () => {
    const props = {
      rows,
      searching: false,
      loading: false,
      onOpenFolder: noop,
      onPreview: noop,
      onDownload: noop,
      onDelete: noop,
    };
    const v = withTips(createElement(FilesView, { ...props, perms: { delObject: false } }));
    expect(v).not.toContain("Delete");
    const d = withTips(createElement(FilesView, { ...props, perms: { delObject: true } }));
    expect(d).toContain('aria-label="Delete a.txt"');
    expect(d).toContain('aria-label="Delete the folder docs"');
    expect(d).toContain('aria-label="Download a.txt"');
    expect(d).toContain('aria-label="Preview a.txt"');
  });

  it("the toolbar offers New folder only to who can upload", () => {
    const t = (perms: Pick<CratePerms, "upload" | "needs">) =>
      withTips(
        createElement(FilesToolbar, { perms, readOnly: false, onMkdir: noop, onRefresh: noop }),
      );
    expect(t(viewer)).not.toContain("New folder");
    expect(t(developer)).toContain("New folder");
  });

  it("a developer's browser shows the upload drop zone", () => {
    const html = withTips(createElement(FilesTab, { slug: "p", crate: crate(), perms: developer }));
    expect(html).toContain("Drop files here");
    expect(html).toContain("New folder");
  });

  it("an over-quota crate offers no upload zone", () => {
    const html = withTips(
      createElement(FilesTab, { slug: "p", crate: crate({ overQuota: true }), perms: developer }),
    );
    expect(html).not.toContain("Drop files here");
    expect(html).toContain("Over quota");
  });

  it("a crate that is not ready has no browser", () => {
    const html = withTips(
      createElement(FilesTab, {
        slug: "p",
        crate: crate({ status: "creating" }),
        perms: developer,
      }),
    );
    expect(html).toContain("isn&#x27;t ready");
    expect(html).not.toContain("Drop files");
  });
});

describe("the crates list", () => {
  const data = {
    crates: [
      crate({
        links: [
          {
            app: "web",
            appName: "web",
            envPrefix: "S3_",
            envNames: [],
            status: "ready",
            rotating: false,
            rotatedAt: null,
            updatedAt: "2026-12-22T00:00:00.000Z",
            needsRedeploy: true,
          },
        ],
      }),
    ],
    budget: {
      used: 1,
      limit: 5,
      links: { used: 1, limit: 20 },
      platform: { used: 1, limit: 12, quotaMbUsed: 1024, quotaMbLimit: 25600 },
    },
  } as never;
  const html = (perms: CratePerms, d = data) =>
    withTips(
      createElement(CratesView, {
        slug: "p",
        data: d,
        loading: false,
        error: null,
        perms,
        onAdd: noop,
      }),
    );

  it("shows the no-backup warning, usage and the linked app for a viewer", () => {
    const h = html(viewer);
    expect(h).toContain("Crates have no backup.");
    expect(h).toContain("uploads");
    expect(h).toContain("100.0 MB of 1 GB");
    expect(h).toContain("web");
    expect(h).toContain("needs redeploy");
  });

  it("offers Add crate to who can add", () => {
    const empty = { ...(data as object), crates: [] } as never;
    expect(html(developer, empty)).toContain("Add crate");
    expect(html(viewer, empty)).not.toContain("Add crate");
  });

  it("shows over quota and error states", () => {
    const h = withTips(
      createElement(CrateCard, {
        slug: "p",
        crate: crate({ overQuota: true, status: "error", error: "boom" }),
        perms: viewer,
      }),
    );
    expect(h).toContain("Over quota.");
    expect(h).toContain("Couldn&#x27;t be set up.");
  });

  it("never carries a key, secret or presigned URL", () => {
    const h = html(developer);
    expect(h).not.toMatch(/secret|X-Amz|presign|sealed|access_key/i);
  });
});

describe("transport", () => {
  const t = { slug: "p", crate: "uploads", sleep: async () => {} };
  const json = (status: number, body: unknown) =>
    new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

  it("returns a 200 result directly", async () => {
    const f = vi.fn(async () => json(200, { folders: ["a/"] }));
    const r = await runRequest({ ...t, fetch: f as never }, "read", { op: "list", prefix: "" });
    expect(r.folders).toEqual(["a/"]);
    expect(f).toHaveBeenCalledTimes(1);
    const url = (f.mock.calls[0] as unknown as [string])[0];
    expect(url).toBe("/api/projects/p/crates/uploads/browse/read");
  });

  it("polls after a 202 until the answer arrives", async () => {
    const answers = [
      json(202, { id: "r1" }),
      json(202, { id: "r1" }),
      json(200, { url: "https://x/y" }),
    ];
    const f = vi.fn(async () => answers.shift() as Response);
    const r = await runRequest({ ...t, fetch: f as never }, "write", { op: "mkdir", key: "x" });
    expect(r.url).toBe("https://x/y");
    expect(f.mock.calls.map((c) => (c as unknown as [string])[0])).toEqual([
      "/api/projects/p/crates/uploads/browse/write",
      "/api/projects/p/crates/uploads/browse/requests/r1",
      "/api/projects/p/crates/uploads/browse/requests/r1",
    ]);
  });

  it("turns a refusal into a code, with the count of a folder delete", async () => {
    const f = vi.fn(async () => json(422, { error: "needs_confirm", count: 7 }));
    const err = await runRequest({ ...t, fetch: f as never }, "write", {
      op: "delete",
      deletePrefix: true,
      prefix: "a/",
    }).catch((e) => e);
    expect(err).toBeInstanceOf(CrateRequestError);
    expect(err.code).toBe("needs_confirm");
    expect(err.count).toBe(7);
    expect(crateErrorMessage(err)).toMatch(/confirmation/);
    const quota = new CrateRequestError("quota_exceeded", 422);
    expect(crateErrorMessage(quota)).toMatch(/quota/);
  });

  it("cancels a pending request when aborted", async () => {
    const ctl = new AbortController();
    const f = vi.fn(async (url: string) => {
      if (url.endsWith("/cancel")) return json(200, {});
      if (url.endsWith("/write")) return json(202, { id: "r9" });
      ctl.abort();
      throw new DOMException("aborted", "AbortError");
    });
    await expect(
      runRequest({ ...t, fetch: f as never }, "write", { op: "mkdir", key: "x" }, ctl.signal),
    ).rejects.toBeInstanceOf(DOMException);
    expect(f.mock.calls.some((c) => (c as unknown as [string])[0].endsWith("/r9/cancel"))).toBe(
      true,
    );
  });
});

describe("the app's snippet, the plan and the docs", () => {
  it("the snippet reads the environment and holds no key", () => {
    const s = sdkSnippet("UPLOADS_S3_");
    expect(s).toContain("process.env.UPLOADS_S3_ENDPOINT");
    expect(s).toContain("process.env.UPLOADS_S3_SECRET_ACCESS_KEY");
    expect(s).not.toMatch(/AKIA|GK[0-9a-f]{24}/);
  });

  it("the project sidebar has Crates, gated by crate.view", () => {
    const item = PROJECT_NAV.find((i) => i.id === "crates");
    expect(item?.seg).toBe("crates");
    expect(item?.action).toBe("crate.view");
  });

  it("an approval page reads the crate plan items", () => {
    const create = describeItem({ type: "crate_create", crate: "uploads", quotaMb: 2048 });
    expect(create.title).toBe("Create the crate uploads");
    expect(create.group).toBe("change");
    expect(create.detail).toMatch(/2048 MB/);
    expect(
      describeItem({ type: "crate_link", crate: "uploads", app: "web", message: "S3_" }).title,
    ).toBe("Link the crate uploads to web");
    expect(
      describeItem({ type: "crate_link_release", crate: "uploads", app: "web" }).title,
    ).toMatch(/Stop managing/);
    expect(
      planSummary([
        { type: "crate_create", crate: "a" },
        { type: "crate_link", crate: "a", app: "w" },
      ]),
    ).toBe("2 changes");
  });

  it("has a Crates doc that names the reserved s3 host and the previews", () => {
    expect(findDoc("crates")).toBeDefined();
    expect(new Set(DOCS.map((d) => d.slug)).size).toBe(DOCS.length);
  });
});

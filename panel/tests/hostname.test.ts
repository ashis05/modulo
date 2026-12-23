import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import {
  appHostFor,
  appSlugFromHost,
  DEFAULT_APP_HOST_TEMPLATE,
  isApex,
  normalize,
  parseAppHostTemplate,
  validate,
} from "../src/shared/hostname";

type Vectors = {
  baseDomain: string;
  normalize: { input: string; want?: string; error?: string }[];
  validate: {
    hostname: string;
    mode: string;
    reason: string;
    repeat?: { label: string; times: number; suffix: string };
  }[];
  apex: { hostname: string; apex: boolean }[];
};

const v: Vectors = JSON.parse(
  readFileSync(new URL("../../contracts/testdata/hostnames.json", import.meta.url), "utf8"),
);

describe("shared hostname vectors", () => {
  it.each(v.normalize)("normalize %j", (c) => {
    const got = normalize(c.input);
    if (c.error) expect(got.ok).toBe(false);
    else expect(got).toEqual({ ok: true, value: c.want });
  });

  it.each(v.validate)("validate %j", (c) => {
    const h = c.repeat ? c.repeat.label.repeat(c.repeat.times) + c.repeat.suffix : c.hostname;
    expect(validate(h, c.mode, v.baseDomain) ?? "").toBe(c.reason);
  });

  it.each(v.apex)("isApex %j", (c) => {
    expect(isApex(c.hostname)).toBe(c.apex);
  });
});

type AppHostVectors = {
  zone: string;
  hosts: { template: string; slug: string; host: string }[];
  inverse: { template: string; host: string; slug: string }[];
  validTemplates: string[];
  badTemplates: string[];
};

const ah: AppHostVectors = JSON.parse(
  readFileSync(new URL("../../contracts/testdata/apphosts.json", import.meta.url), "utf8"),
);

describe("app hostname template vectors (shared with the agent)", () => {
  it.each(ah.hosts)("renders $template for $slug", (c) => {
    expect(appHostFor(c.template, c.slug, ah.zone)).toBe(c.host);
  });
  it.each(ah.inverse)("inverts $host under $template", (c) => {
    expect(appSlugFromHost(c.template, c.host, ah.zone) ?? "").toBe(c.slug);
  });
  it.each(ah.validTemplates)("accepts %s", (t) => {
    expect(typeof parseAppHostTemplate(t)).toBe("object");
  });
  it.each(ah.badTemplates)("refuses %j", (t) => {
    expect(typeof parseAppHostTemplate(t)).toBe("string");
  });
  it("defaults to <app>-app.<zone>, also for an empty template", () => {
    expect(DEFAULT_APP_HOST_TEMPLATE).toBe("{app}-app.{zone}");
    expect(appHostFor("", "blog", "platform.test")).toBe("blog-app.platform.test");
  });
});

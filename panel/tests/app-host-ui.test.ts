import { describe, expect, it } from "vitest";
import { appHost } from "../src/web/lib/instance";

// What the web app shows as an app's address: the instance's
// APP_HOST_TEMPLATE rendered for the slug, never a constant in the web app.
describe("appHost (the address the panel shows)", () => {
  const def = { appDomain: "platform.test", appHostTemplate: "{app}-app.{zone}" };
  it("shows <app>-app.<zone> by default", () => {
    expect(appHost("blog", def)).toBe("blog-app.platform.test");
    expect(appHost("modulo", def)).toBe("modulo-app.platform.test");
  });
  it("renders the placeholder hint", () => {
    expect(appHost("<app>", def)).toBe("<app>-app.platform.test");
  });
  it("follows an overridden template", () => {
    expect(appHost("blog", { ...def, appHostTemplate: "{app}.{zone}" })).toBe("blog.platform.test");
    expect(appHost("blog", { ...def, appHostTemplate: "app-{app}.{zone}" })).toBe(
      "app-blog.platform.test",
    );
  });
  it("shows the bare slug before the instance is known", () => {
    expect(appHost("blog", { appDomain: "", appHostTemplate: "{app}-app.{zone}" })).toBe("blog");
  });
});

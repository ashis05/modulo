import { Link } from "@tanstack/react-router";
import type { CratesData } from "../lib/queries";

// The "Storage" card on an app's overview: the crates linked to this app and the variable
// prefix each one uses. Names only; the key and secret are never here. Pure, so it can be
// rendered in tests.
export function AppStorageView({
  slug,
  app,
  data,
}: {
  slug: string;
  app: string;
  data: CratesData | undefined;
}) {
  const mine = (data?.crates ?? []).flatMap((c) =>
    c.links.filter((l) => l.app === app).map((l) => ({ crate: c.name, link: l })),
  );
  return (
    <div className="ap-card">
      <div className="ap-label">storage</div>
      {mine.length === 0 ? (
        <p className="ap-mute" style={{ margin: 0 }}>
          No crate linked.{" "}
          <Link to="/projects/$slug/crates" params={{ slug }} className="ap-link">
            Crates
          </Link>
        </p>
      ) : (
        <dl className="ap-kv">
          {mine.map(({ crate, link }) => (
            <div key={`${crate}/${link.envPrefix}`} style={{ display: "contents" }}>
              <dt>
                <Link
                  to="/projects/$slug/crates/$crate"
                  params={{ slug, crate }}
                  className="ap-mono ap-link"
                >
                  {crate}
                </Link>
              </dt>
              <dd className="ap-mono">
                {link.envPrefix}*
                {link.needsRedeploy && <span className="ap-sm"> · needs redeploy</span>}
              </dd>
            </div>
          ))}
        </dl>
      )}
    </div>
  );
}

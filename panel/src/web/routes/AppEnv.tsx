import { useQuery } from "@tanstack/react-query";
import { EnvTable } from "../components/EnvTable";
import { envQuery } from "../lib/queries";
import { useTitle } from "../lib/title";

// Environment variables of one app. Write-only: the list shows names and when each was
// set, never a value.
export function AppEnv({ slug, app }: { slug: string; app: string }) {
  useTitle("Environment");
  // Same query (and cache entry) as the table. Variables a database link adds at deploy: names
  // only, no value exists here.
  const env = useQuery(envQuery(slug, app));
  const linked = (env.data?.links ?? []).map((l) => ({
    db: l.database,
    envKey: l.key,
  }));
  const crateLinks = env.data?.crateLinks ?? [];
  return (
    <>
      <EnvTable
        slug={slug}
        app={app}
        header={{
          label: "write-only",
          title: "Environment",
          sub: (
            <span>Values are sealed with the agent's public key and are never shown again.</span>
          ),
        }}
      />
      {linked.length > 0 && (
        <div className="rise ap-i2">
          <h2 className="ap-h3">From databases</h2>
          <div className="ap-panel">
            {linked.map((l) => (
              <div key={`${l.db}/${l.envKey}`} className="ap-linked">
                <span className="ap-mono">{l.envKey}</span>
                <span className="ap-sm">
                  Set by database <span className="ap-mono">{l.db}</span>. Added at deploy. Change
                  it on the Databases page.
                </span>
              </div>
            ))}
          </div>
        </div>
      )}
      {crateLinks.length > 0 && (
        <div className="rise ap-i2">
          <h2 className="ap-h3">From crates</h2>
          <div className="ap-panel">
            {crateLinks.map((l) => (
              <div key={`${l.crate}/${l.envPrefix}`} className="ap-linked">
                <span className="ap-mono">{l.keys.join(", ")}</span>
                <span className="ap-sm">
                  Set by crate <span className="ap-mono">{l.crate}</span>. Added at deploy. Change
                  it on the Crates page.
                </span>
              </div>
            ))}
          </div>
        </div>
      )}
    </>
  );
}

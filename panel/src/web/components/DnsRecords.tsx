import { IconCheck, IconCopy, IconRefresh } from "@tabler/icons-react";
import { useEffect, useRef, useState } from "react";
import { ApBan, ApTable } from "./ApUi";
import { Gated } from "./Gated";
import { Btn, cx, ico, Time } from "./ui";

export type DnsRecord = { type: string; name: string; value: string };

// A read-only mono value with a copy button (design: CopyField). Never for
// secrets; the DNS records are public by nature.
export function CopyField({ value, label }: { value: string; label: string }) {
  const [done, setDone] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);
  return (
    <div className="ap-copy">
      <span className="v" title={value}>
        {value}
      </span>
      <button
        type="button"
        className={cx(done && "done")}
        title="Copy"
        aria-label={done ? `Copied ${label}` : `Copy ${label}`}
        onClick={() => {
          navigator.clipboard?.writeText(value).catch(() => {});
          setDone(true);
          clearTimeout(timer.current);
          timer.current = setTimeout(() => setDone(false), 1400);
        }}
      >
        {done ? <IconCheck {...ico} /> : <IconCopy {...ico} />}
      </button>
    </div>
  );
}

const COLS = ["Type", "Name", { h: "Value", cls: "grow" }];

// "Add these records" for a pending or failed domain: the DNS records the
// user creates at their provider, the agent's last words, and Check again.
export function DnsRecords({
  hostname,
  status,
  records,
  error,
  lastCheckedAt,
  canCheck,
  needs,
  checking,
  checkError,
  onCheck,
}: {
  hostname: string;
  status: string;
  records: DnsRecord[];
  error: string | null;
  lastCheckedAt: string | Date | null;
  canCheck: boolean;
  needs?: string;
  checking: boolean;
  checkError?: string | null;
  onCheck: () => void;
}) {
  const failed = status === "failed";
  return (
    <div className="ap-card ap-dns rise">
      <div className="top">
        <h3 className="ap-dns-h">
          {records.length > 0 ? "Add these records for " : "Records for "}
          <span className="ap-mono">{hostname}</span>
        </h3>
        <span className="ap-sm">at your DNS provider</span>
      </div>
      <div className="ap-dns-body">
        {records.length === 0 ? (
          // A failed row with no records only has its reason (shown below), not "waiting".
          !failed && (
            <p className="ap-sm">
              Waiting for Cloudflare to say which records are needed. This takes a few seconds.
            </p>
          )
        ) : (
          <ApTable cols={COLS} label={`DNS records for ${hostname}`}>
            {records.map((r) => (
              <tr key={`${r.type}:${r.name}`}>
                <td>
                  <span className="ap-chip">{r.type}</span>
                </td>
                <td>
                  <CopyField value={r.name} label={`${r.type} name`} />
                </td>
                <td className="grow">
                  <CopyField value={r.value} label={`${r.type} value`} />
                </td>
              </tr>
            ))}
          </ApTable>
        )}
        {error && (
          <div className="ap-dns-gap">
            <ApBan
              tone="bad"
              acts={
                failed && (
                  <Gated allowed={canCheck} needs={needs}>
                    <Btn
                      size="sm"
                      icon={<IconRefresh {...ico} />}
                      disabled={!canCheck}
                      loading={checking}
                      onClick={onCheck}
                    >
                      Check again
                    </Btn>
                  </Gated>
                )
              }
            >
              <b className="font-medium">Cloudflare says:</b> {error}
            </ApBan>
          </div>
        )}
        <div className="ap-dns-foot ap-sm">
          <span>
            {failed ? "Not checked automatically any more." : "Checking every minute."}{" "}
            {lastCheckedAt ? (
              <>
                Last checked <Time iso={lastCheckedAt} />.
              </>
            ) : (
              "Not checked yet."
            )}{" "}
            DNS changes usually take a few minutes, sometimes a few hours. You can leave this page.
          </span>
          {!(failed && error) && (
            <Gated allowed={canCheck} needs={needs}>
              <Btn
                size="sm"
                icon={<IconRefresh {...ico} />}
                disabled={!canCheck}
                loading={checking}
                onClick={onCheck}
              >
                Check again
              </Btn>
            </Gated>
          )}
        </div>
        {checkError && (
          <div className="ap-dns-gap">
            <ApBan tone="bad">{checkError}</ApBan>
          </div>
        )}
      </div>
    </div>
  );
}

import { IconArchive, IconRestore } from "@tabler/icons-react";
import { type ReactNode, useState } from "react";
import { type BackupItem, backupErrorText, formatBytes } from "../lib/backups";
import { RestoreDialog } from "./RestoreDialog";
import { Btn, Empty, ico, Table, Tag, Time } from "./ui";

const STATUS: Record<string, string> = {
  queued: "Waiting",
  running: "Running",
  done: "Done",
  failed: "Failed",
  pruned: "Removed by retention",
};

// What each kind means, shown on hover and read by screen readers.
const KIND_HELP: Record<string, string> = {
  daily: "A nightly backup.",
  weekly: "The Sunday backup, kept longer.",
  manual: "Made by pressing Back up now.",
  final: "Taken just before the database was deleted. Never removed by retention.",
};

// The list of backups, newest first, and the restore dialog. `canRestore` only
// shows or hides the button: the API refuses anyone who may not.
export function BackupList({
  slug,
  backups,
  showDatabase,
  empty,
}: {
  slug: string;
  backups: (BackupItem & { databaseExists?: boolean })[];
  showDatabase?: boolean;
  empty: ReactNode;
}) {
  const [picked, setPicked] = useState<BackupItem | null>(null);
  if (backups.length === 0) {
    return (
      <Empty icon={<IconArchive {...ico} className="ico lg" />} title="No backups yet">
        {empty}
      </Empty>
    );
  }
  return (
    <>
      <Table
        label="Backups"
        stack
        cols={[
          ...(showDatabase ? ["Database"] : []),
          "Kind",
          "When",
          "Size",
          "Status",
          "Key",
          { h: "", cls: "r" },
        ]}
      >
        {backups.map((b) => (
          <tr key={b.id}>
            {showDatabase && (
              <td className="mono">
                {b.databaseSlug}
                {b.databaseExists === false && (
                  <>
                    {" "}
                    <Tag tone="bad">deleted</Tag>
                  </>
                )}
              </td>
            )}
            <td>
              <span title={KIND_HELP[b.kind]}>
                <Tag>{b.kind}</Tag>
              </span>
            </td>
            <td>
              <Time iso={b.finishedAt ?? b.createdAt} />
            </td>
            <td className="mono">{formatBytes(b.sizeBytes)}</td>
            <td>
              <span
                className={`st ${b.status === "done" ? "ready" : b.status === "failed" ? "failed" : "building"} pill`}
              >
                <i aria-hidden="true" />
                {STATUS[b.status] ?? b.status}
              </span>
              {b.status === "failed" && (
                <div className="muted sm">{backupErrorText(b.errorCode)}</div>
              )}
              {b.errorCode === "prune_failed" && b.status === "done" && (
                <div className="muted sm">{backupErrorText(b.errorCode)}</div>
              )}
            </td>
            <td>
              {b.recipientFingerprint ? (
                <span
                  className={b.otherKey ? "tag bad mono" : "mono"}
                  title={
                    b.otherKey
                      ? "Encrypted to a different key than the one saved now. Use the old private key to restore it."
                      : "The key this backup is encrypted to"
                  }
                >
                  {b.recipientFingerprint}
                  {b.otherKey ? " (older key)" : ""}
                </span>
              ) : (
                <span className="muted">-</span>
              )}
            </td>
            <td className="r">
              {b.restorable && (
                <Btn size="sm" icon={<IconRestore {...ico} />} onClick={() => setPicked(b)}>
                  Restore
                </Btn>
              )}
            </td>
          </tr>
        ))}
      </Table>
      <RestoreDialog slug={slug} backup={picked} onClose={() => setPicked(null)} />
    </>
  );
}

import { ApiError } from "./rules";

// Fields a modulo.yml owns (apps.managed_fields). The panel edits them under
// other names, so this maps each panel field to its key in the file. A field the
// file did not write is never owned.

export const PANEL_TO_FILE = {
  rootDir: "root",
  port: "port",
  healthPath: "health",
  healthTimeoutSeconds: "health_timeout",
  memoryMb: "memory",
  cpuMillis: "cpu",
  readOnlyRootfs: "read_only",
  releaseCommand: "release",
  releaseTimeoutSeconds: "release_timeout",
  rollbackCommand: "rollback",
} as const;

export type OwnedApp = { configSourceId: string | null; managedFields: string[] };

// Throws 409 managed_by_file naming the fields (file keys, and the panel's own names).
export function refuseManagedEdit(app: OwnedApp, changedPanelFields: string[]): void {
  const keys: string[] = [];
  const panel: string[] = [];
  for (const f of changedPanelFields) {
    if (f === "productionBranch" || f === "repoId") {
      // The repo and branch of an app whose file is connected are not the panel's to move.
      if (app.configSourceId) {
        keys.push("branch");
        panel.push(f);
      }
      continue;
    }
    const key = PANEL_TO_FILE[f as keyof typeof PANEL_TO_FILE];
    if (key && app.managedFields.includes(key)) {
      keys.push(key);
      panel.push(f);
    }
  }
  if (keys.length > 0)
    throw new ApiError(409, "managed_by_file", { fields: keys, panelFields: panel });
}

// Linking, unlinking or re-keying a database of an app whose file owns `databases`,
// or any link the file created.
export function refuseManagedLink(app: OwnedApp, link: { configSourceId: string | null } | null) {
  if (app.managedFields.includes("databases") || link?.configSourceId) {
    throw new ApiError(409, "managed_by_file", {
      fields: ["databases"],
      panelFields: ["databases"],
    });
  }
}

// Linking, unlinking or re-prefixing a crate of an app whose file owns `crates`.
export function refuseManagedCrateLink(app: OwnedApp) {
  if (app.managedFields.includes("crates")) {
    throw new ApiError(409, "managed_by_file", { fields: ["crates"], panelFields: ["crates"] });
  }
}

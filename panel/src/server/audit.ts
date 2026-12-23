import { auditLog, type DB, type Tx } from "./db";

export type AuditEvent = {
  actorId: string | null;
  projectId?: string | null;
  action: string;
  target?: string | null;
  metadata?: Record<string, unknown>;
};

// Append to the audit log. Pass the transaction when the change it records
// is part of one, so both commit or neither does.
export async function audit(q: DB | Tx, e: AuditEvent): Promise<void> {
  await q.insert(auditLog).values({
    actorId: e.actorId,
    projectId: e.projectId ?? null,
    action: e.action,
    target: e.target ?? null,
    metadata: e.metadata ?? {},
  });
}

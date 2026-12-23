import { IconAlertTriangle, IconTrash } from "@tabler/icons-react";
import type { ReactNode } from "react";
import { useEffect, useState } from "react";
import { Modal } from "./Dialog";
import { Banner, Btn, Field, ico, TextInput } from "./ui";

// Confirm a write. Same typed-name pattern as the delete dialogs: a destructive
// change needs the database name; anything else a simple confirm. The panel and
// the agent both check the typed name again.
export function ConfirmWrite({
  open,
  onOpenChange,
  title,
  description,
  preview,
  destructive,
  dbName,
  actionLabel,
  busy,
  onConfirm,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  description: ReactNode;
  preview?: ReactNode;
  destructive: boolean;
  dbName: string;
  actionLabel: string;
  busy?: boolean;
  onConfirm: (typedName: string | undefined) => void;
}) {
  const [typed, setTyped] = useState("");
  useEffect(() => {
    if (!open) setTyped("");
  }, [open]);
  const ok = !destructive || typed === dbName;
  return (
    <Modal
      open={open}
      onOpenChange={onOpenChange}
      title={title}
      description={description}
      footer={
        <>
          <Btn onClick={() => onOpenChange(false)}>Cancel</Btn>
          <Btn
            kind={destructive ? "danger" : "primary"}
            icon={destructive ? <IconTrash {...ico} /> : undefined}
            disabled={!ok}
            loading={busy}
            onClick={() => onConfirm(destructive ? typed : undefined)}
          >
            {actionLabel}
          </Btn>
        </>
      }
    >
      <div className="stack" style={{ gap: 12 }}>
        {preview}
        <Banner tone="bad" icon={<IconAlertTriangle {...ico} />}>
          <b>There is no backup.</b> You can't undo this.
        </Banner>
        {destructive && (
          <Field label={`Type ${dbName} to confirm`}>
            <TextInput
              mono
              value={typed}
              onChange={(e) => setTyped(e.target.value)}
              autoComplete="off"
              spellCheck={false}
              aria-label="Database name"
            />
          </Field>
        )}
      </div>
    </Modal>
  );
}

import { IconAlertTriangle, IconInfoCircle, IconPackage, IconRocket } from "@tabler/icons-react";
import type { ReactNode } from "react";
import {
  clip,
  describeItem,
  groupOf,
  type ItemGroup,
  type ItemView,
  PLAN_GROUPS,
  type PlanItem,
  type RemovalChoice,
  type RemovalChoices,
  removalDone,
  statusLabel,
  whoLabel,
} from "../lib/changes";
import { cx, Field, ico, TextInput } from "./ui";

// The plan of a change request in plain words. Every string from a commit, a login,
// a file or a plan is drawn as a text node, never as HTML, and cut short first.

const GROUP_ICON: Record<ItemGroup, ReactNode> = {
  problem: <IconAlertTriangle {...ico} />,
  change: <IconPackage {...ico} />,
  deploy: <IconRocket {...ico} />,
  note: <IconInfoCircle {...ico} />,
};

export function ChangeStatus({ status }: { status: string }) {
  const tone =
    status === "pending"
      ? "queued"
      : status === "applied"
        ? "ready"
        : status === "applying"
          ? "building"
          : status === "failed"
            ? "failed"
            : "cancelled";
  return (
    <span className={cx("st", tone)}>
      <i aria-hidden="true" />
      {statusLabel(status)}
    </span>
  );
}

/** Who asked. A pusher with no Modulo user is named by GitHub login and said to be unmatched. */
export function Who({
  change,
}: {
  change: { requestedByLogin?: string | null; pusherLogin?: string | null };
}) {
  const w = whoLabel(change);
  return (
    <span className="chg-who">
      <span className="chg-name">
        {w.unmatched && w.name !== "Unknown" ? `@${w.name}` : w.name}
      </span>
      {w.unmatched && <span className="ap-sm"> not matched to a Modulo user</span>}
    </span>
  );
}

function FieldLines({ fields }: { fields: ItemView["fields"] }) {
  if (fields.length === 0) return null;
  return (
    <dl className="chg-fields">
      {fields.map((f) => (
        <div key={f.label} className="chg-field">
          <dt>{f.label}</dt>
          <dd>
            {f.from !== null ? (
              <>
                <span className="chg-from">
                  <span className="sr-only">from </span>
                  {f.from}
                </span>
                <span aria-hidden="true" className="chg-arrow">
                  →
                </span>
                <span className="chg-to">
                  <span className="sr-only"> to </span>
                  {f.to}
                </span>
              </>
            ) : (
              <span className="chg-to">{f.to}</span>
            )}
          </dd>
        </div>
      ))}
    </dl>
  );
}

function RemovalPicker({
  app,
  choice,
  onChange,
  disabled,
}: {
  app: string;
  choice: RemovalChoice | undefined;
  onChange: (c: RemovalChoice | undefined) => void;
  disabled: boolean;
}) {
  const name = `removal-${app}`;
  const del = choice?.action === "delete";
  return (
    <fieldset className="chg-rm" disabled={disabled}>
      <legend>What should happen to {clip(app, 60)}?</legend>
      <label className="chg-opt">
        <input
          type="radio"
          name={name}
          checked={choice?.action === "keep"}
          onChange={() => onChange({ action: "keep" })}
        />
        <span>
          <b>Keep it, manage in panel</b>
          <span className="ap-sm">
            The app keeps running as it is. The file stops managing it, and you edit it in the
            panel.
          </span>
        </span>
      </label>
      <label className="chg-opt">
        <input
          type="radio"
          name={name}
          checked={del}
          onChange={() => onChange({ action: "delete", typed: del ? choice.typed : "" })}
        />
        <span>
          <b>Delete it</b>
          <span className="ap-sm">
            Stops the app and removes its environment variables, custom domains, builds and images.
            This can't be undone.
          </span>
        </span>
      </label>
      {del && (
        <Field
          label={`Type ${clip(app, 60)} to delete it`}
          error={choice.typed !== "" && !removalDone(app, choice)}
        >
          <TextInput
            mono
            value={choice.typed}
            autoComplete="off"
            onChange={(e) => onChange({ action: "delete", typed: e.target.value })}
          />
        </Field>
      )}
    </fieldset>
  );
}

export function PlanView({
  plan,
  choices,
  onChoice,
  canChoose,
}: {
  plan: readonly PlanItem[];
  choices: RemovalChoices;
  onChoice: (app: string, c: RemovalChoice | undefined) => void;
  /** An admin looking at a request that is still waiting. Others see the plan only. */
  canChoose: boolean;
}) {
  if (plan.length === 0) {
    return <p className="ap-mute">This request changes nothing in the project.</p>;
  }
  return (
    <div className="chg-plan">
      {PLAN_GROUPS.map((g) => {
        const items = plan.filter((i) => groupOf(i.type) === g.id);
        if (items.length === 0) return null;
        return (
          <section key={g.id} className={cx("chg-group", g.id)} aria-label={g.title}>
            <h3 className="ap-label">
              {g.title} <span className="chg-count">{items.length}</span>
            </h3>
            <ul className="chg-list">
              {items.map((item, i) => {
                const v = describeItem(item);
                return (
                  // biome-ignore lint/suspicious/noArrayIndexKey: plan items have no id; the list never reorders
                  <li key={i} className={cx("chg-item", g.id)}>
                    <span className="chg-ico" aria-hidden="true">
                      {GROUP_ICON[g.id]}
                    </span>
                    <div className="chg-body">
                      <div className="chg-title">
                        {v.group === "problem" && <span className="tag bad">blocks approval</span>}
                        {v.title}
                      </div>
                      {v.detail && item.type !== "app_remove" && (
                        <p className={cx("chg-detail", g.id === "problem" && "bad")}>{v.detail}</p>
                      )}
                      <FieldLines fields={v.fields} />
                      {item.type === "app_remove" && item.app && (
                        <RemovalPicker
                          app={item.app}
                          choice={choices[item.app]}
                          onChange={(c) => onChoice(item.app as string, c)}
                          disabled={!canChoose}
                        />
                      )}
                    </div>
                  </li>
                );
              })}
            </ul>
          </section>
        );
      })}
    </div>
  );
}

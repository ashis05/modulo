import { useEffect, useRef } from "react";

// The in-cell editor of the Tables grid. Type-aware where it is cheap: a select for booleans,
// a textarea for json and long text, a text input for everything else, and a "Set NULL" button
// (an empty input is the empty string, never NULL).
//
// Keys: Enter commits and moves down, Tab and Shift+Tab commit and move sideways, Escape
// cancels, Ctrl+Shift+Backspace sets NULL. In a textarea Shift+Enter inserts a newline.
// Leaving the editor (blur) commits, like a spreadsheet; the NULL button keeps focus so it
// does not count as leaving.

export type EditMove = "down" | "next" | "prev" | "stay";
export type EditDone =
  | { kind: "commit"; value: string | null; move: EditMove }
  | { kind: "cancel" };

export type EditorKind = "bool" | "textarea" | "text";

export function editorKind(type: string, initial: string | null): EditorKind {
  const t = type.toLowerCase();
  if (t === "bool") return "bool";
  if (t === "json" || t === "jsonb") return "textarea";
  if (initial !== null && (initial.length > 80 || initial.includes("\n"))) return "textarea";
  return "text";
}

export function CellEditor({
  type,
  column,
  rowLabel,
  initial,
  onDone,
}: {
  type: string;
  column: string;
  rowLabel: string;
  initial: string | null;
  onDone: (d: EditDone) => void;
}) {
  const kind = editorKind(type, initial);
  const el = useRef<HTMLInputElement & HTMLTextAreaElement & HTMLSelectElement>(null);
  const done = useRef(false);
  const settle = (d: EditDone) => {
    if (done.current) return;
    done.current = true;
    onDone(d);
  };
  const read = (): string | null => {
    const v = el.current?.value;
    return v === undefined ? initial : v;
  };

  useEffect(() => {
    const e = el.current;
    if (!e) return;
    e.focus();
    if (kind !== "bool") e.select();
  }, [kind]);

  const label = `Edit ${column}, ${rowLabel}`;
  const onKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      settle({ kind: "cancel" });
    } else if (e.key === "Enter" && !(kind === "textarea" && e.shiftKey)) {
      e.preventDefault();
      settle({ kind: "commit", value: read(), move: "down" });
    } else if (e.key === "Tab") {
      e.preventDefault();
      settle({ kind: "commit", value: read(), move: e.shiftKey ? "prev" : "next" });
    } else if (e.key === "Backspace" && e.shiftKey && (e.ctrlKey || e.metaKey)) {
      e.preventDefault();
      settle({ kind: "commit", value: null, move: "stay" });
    }
  };
  const onBlur = () => settle({ kind: "commit", value: read(), move: "stay" });

  const start = initial ?? "";
  return (
    <span className="ce" data-kind={kind}>
      {kind === "bool" ? (
        <select
          ref={el}
          className="ce-in"
          aria-label={label}
          defaultValue={initial === "t" || initial === "true" ? "t" : "f"}
          onKeyDown={onKeyDown}
          onBlur={onBlur}
        >
          <option value="t">true</option>
          <option value="f">false</option>
        </select>
      ) : kind === "textarea" ? (
        <textarea
          ref={el}
          className="ce-in ce-area"
          aria-label={label}
          defaultValue={start}
          rows={4}
          spellCheck={false}
          onKeyDown={onKeyDown}
          onBlur={onBlur}
        />
      ) : (
        <input
          ref={el}
          className="ce-in"
          aria-label={label}
          defaultValue={start}
          spellCheck={false}
          autoComplete="off"
          onKeyDown={onKeyDown}
          onBlur={onBlur}
        />
      )}
      <button
        type="button"
        className="ce-null"
        tabIndex={-1}
        title="Set NULL (Ctrl+Shift+Backspace)"
        aria-label={`Set ${column} to NULL`}
        onMouseDown={(e) => e.preventDefault()}
        onClick={() => settle({ kind: "commit", value: null, move: "stay" })}
      >
        NULL
      </button>
    </span>
  );
}

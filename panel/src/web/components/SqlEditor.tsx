import type { KeyboardEvent, RefObject, SyntheticEvent, UIEvent } from "react";
import { useEffect, useRef } from "react";
import { highlightSql, lineCount } from "../lib/sqlHighlight";

// The console editor: a line-number gutter, and a plain textarea over a
// coloured copy of its text (a <pre>, filled with React text nodes, never HTML). The textarea is
// still the real control: its text is transparent, its caret and selection show. Ctrl or Cmd +
// Enter runs. Tab is left alone so keyboard users can leave the field. The text lives in the
// page's state only: no draft saving, no URL. The page reads the selection through `inputRef`
// at the moment Run is pressed, and hears about it through `onSelectionChange` so the button can
// say "Run selection".
export function SqlEditor({
  value,
  onChange,
  onRun,
  disabled,
  inputRef,
  onSelectionChange,
}: {
  value: string;
  onChange: (v: string) => void;
  onRun: () => void;
  disabled?: boolean;
  inputRef?: RefObject<HTMLTextAreaElement | null>;
  onSelectionChange?: (start: number, end: number) => void;
}) {
  const local = useRef<HTMLTextAreaElement | null>(null);
  const pre = useRef<HTMLPreElement | null>(null);
  const gut = useRef<HTMLDivElement | null>(null);
  // A click inside the field that collapses the selection fires no select event,
  // so the "Run selection" label would stay. selectionchange hears every change.
  useEffect(() => {
    const onChange = () => {
      const t = local.current;
      if (t && document.activeElement === t) onSelectionChange?.(t.selectionStart, t.selectionEnd);
    };
    document.addEventListener("selectionchange", onChange);
    return () => document.removeEventListener("selectionchange", onChange);
  }, [onSelectionChange]);
  const setRef = (el: HTMLTextAreaElement | null) => {
    local.current = el;
    if (inputRef) inputRef.current = el;
  };
  const onKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) {
      e.preventDefault();
      if (!disabled) onRun();
    }
  };
  const onSelect = (e: SyntheticEvent<HTMLTextAreaElement>) => {
    const t = e.currentTarget;
    onSelectionChange?.(t.selectionStart, t.selectionEnd);
  };
  // The coloured copy and the gutter follow the textarea's scroll.
  const onScroll = (e: UIEvent<HTMLTextAreaElement>) => {
    const t = e.currentTarget;
    if (pre.current) {
      pre.current.scrollTop = t.scrollTop;
      pre.current.scrollLeft = t.scrollLeft;
    }
    if (gut.current) gut.current.scrollTop = t.scrollTop;
  };
  const n = lineCount(value);
  let at = 0;
  return (
    <div className="edit">
      <div className="gut" ref={gut} aria-hidden="true">
        {Array.from({ length: n }, (_, i) => i + 1).join("\n")}
      </div>
      <div className="ed-body">
        <pre ref={pre} aria-hidden="true">
          {highlightSql(value).map((t) => {
            const key = at;
            at += t.text.length;
            return t.cls ? (
              <span key={key} className={t.cls}>
                {t.text}
              </span>
            ) : (
              t.text
            );
          })}
          {"\n"}
        </pre>
        <textarea
          ref={setRef}
          aria-label="SQL"
          value={value}
          onChange={(e) => onChange(e.target.value)}
          onKeyDown={onKeyDown}
          onSelect={onSelect}
          onScroll={onScroll}
          spellCheck={false}
          autoComplete="off"
          autoCapitalize="off"
          maxLength={65536}
          placeholder="SELECT * FROM books LIMIT 10;"
        />
      </div>
    </div>
  );
}

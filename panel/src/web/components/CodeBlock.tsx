import { IconCheck, IconCopy } from "@tabler/icons-react";
import { useEffect, useRef, useState } from "react";
import { cx, ico } from "./ui";

// A read-only code sample with a copy button. For documentation only: never put a secret in one.
export function CodeBlock({ code, label }: { code: string; label: string }) {
  const [done, setDone] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);
  return (
    <div className="codeblock">
      <pre>
        <code>{code}</code>
      </pre>
      <button
        type="button"
        className={cx(done && "done")}
        title="Copy"
        aria-label={done ? `Copied ${label}` : `Copy ${label}`}
        onClick={() => {
          navigator.clipboard?.writeText(code).catch(() => {});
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

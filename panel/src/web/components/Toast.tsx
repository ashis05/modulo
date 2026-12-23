import { IconCircleCheck } from "@tabler/icons-react";
import { createContext, type ReactNode, useCallback, useContext, useRef, useState } from "react";
import { ico } from "./ui";

const ToastCtx = createContext<(msg: string) => void>(() => {});
export const useToast = () => useContext(ToastCtx);

// A solid pill, bottom centre, above everything (never glass). The live region is always
// mounted so a screen reader hears the message when it appears.
export function ToastProvider({ children }: { children: ReactNode }) {
  const [msg, setMsg] = useState<string | null>(null);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const show = useCallback((m: string) => {
    setMsg(m);
    clearTimeout(timer.current);
    timer.current = setTimeout(() => setMsg(null), 3200);
  }, []);
  return (
    <ToastCtx.Provider value={show}>
      {children}
      <div className="toasts" aria-live="polite" role="status">
        {msg && (
          <div className="toast">
            <IconCircleCheck {...ico} className="ico ok" />
            {msg}
          </div>
        )}
      </div>
    </ToastCtx.Provider>
  );
}

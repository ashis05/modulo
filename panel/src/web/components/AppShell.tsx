import { Outlet, useRouterState } from "@tanstack/react-router";
import { Tooltip } from "radix-ui";
import { useEffect, useRef } from "react";
import { Navbar } from "./Navbar";
import { SIDEBAR_SLOT } from "./Sidebar";

// The Frosted Deck shell: a floating glass navbar over a calm backdrop, a slot for the
// current sidebar, and the page. Tab order is skip link, navbar, sidebar, page.

/** The backdrop and noise layers are on only while the shell is: sign-in stays plain. */
function useBackdrop() {
  useEffect(() => {
    document.body.classList.add("has-backdrop");
    return () => document.body.classList.remove("has-backdrop");
  }, []);
}

/** On each route change, move focus to the page's h1 (tabIndex -1), so a keyboard or screen
 *  reader user lands on the new page. The h1 may arrive after data, so ask a few times. */
function useFocusHeading(pathname: string) {
  const first = useRef(true);
  // biome-ignore lint/correctness/useExhaustiveDependencies: runs when the path changes
  useEffect(() => {
    if (first.current) {
      first.current = false;
      return;
    }
    let tries = 0;
    const t = setInterval(() => {
      const h = document.querySelector<HTMLElement>("#main h1");
      if (h || ++tries > 12) {
        clearInterval(t);
        const el = h ?? document.getElementById("main");
        if (h) h.tabIndex = -1;
        el?.focus({ preventScroll: true });
      }
    }, 60);
    return () => clearInterval(t);
  }, [pathname]);
}

export function AppShell() {
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  useBackdrop();
  useFocusHeading(pathname);
  return (
    <Tooltip.Provider delayDuration={200}>
      <a href="#main" className="skip">
        Skip to content
      </a>
      <Navbar />
      <div id={SIDEBAR_SLOT} />
      <main className="page" id="main" tabIndex={-1}>
        <div className="inner">
          <Outlet />
        </div>
      </main>
    </Tooltip.Provider>
  );
}

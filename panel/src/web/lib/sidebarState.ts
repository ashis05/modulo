import { useSyncExternalStore } from "react";

// The sidebar's collapsed state. Two inputs:
//   manual  the person's own choice, the only thing stored (localStorage);
//   auto    the Tables page folded the sidebar for room. Memory only, never stored.
// Rules: entering Tables collapses an open sidebar and remembers it did;
// leaving restores it only if it was the page that collapsed it; a manual toggle always wins and
// clears auto, so a reload on Tables never "remembers" an automatic collapse.

export const COLLAPSED_KEY = "modulo.sidebar.collapsed";

export type SidebarState = { manual: boolean; auto: boolean };

export const collapsedOf = (s: SidebarState): boolean => s.auto || s.manual;

export function enterTables(s: SidebarState): SidebarState {
  return collapsedOf(s) ? s : { ...s, auto: true };
}
export function leaveTables(s: SidebarState): SidebarState {
  return s.auto ? { ...s, auto: false } : s;
}
export function toggle(s: SidebarState): SidebarState {
  return { manual: !collapsedOf(s), auto: false };
}

export function readManual(storage: Pick<Storage, "getItem"> | undefined): boolean {
  try {
    return (storage ? storage.getItem(COLLAPSED_KEY) : null) === "1";
  } catch {
    return false;
  }
}

function storage(): Storage | undefined {
  try {
    return typeof localStorage === "undefined" ? undefined : localStorage;
  } catch {
    return undefined;
  }
}

let state: SidebarState = { manual: readManual(storage()), auto: false };
const subs = new Set<() => void>();

function set(next: SidebarState) {
  if (next === state) return;
  const manualChanged = next.manual !== state.manual;
  state = next;
  if (manualChanged) {
    try {
      storage()?.setItem(COLLAPSED_KEY, next.manual ? "1" : "0");
    } catch {
      /* private mode: the choice just lasts this tab */
    }
  }
  for (const f of subs) f();
}

export const sidebar = {
  get: () => state,
  enterTables: () => set(enterTables(state)),
  leaveTables: () => set(leaveTables(state)),
  toggle: () => set(toggle(state)),
  /** Tests only. */
  reset: (s: SidebarState = { manual: false, auto: false }) => {
    state = s;
    for (const f of subs) f();
  },
  subscribe: (f: () => void) => {
    subs.add(f);
    return () => subs.delete(f);
  },
};

export function useSidebarCollapsed(): boolean {
  return collapsedOf(useSyncExternalStore(sidebar.subscribe, sidebar.get, sidebar.get));
}

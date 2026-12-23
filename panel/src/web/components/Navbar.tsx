import {
  IconBook,
  IconChevronDown,
  IconDatabaseExport,
  IconFolderPlus,
  IconFolders,
  IconHistory,
  IconLogout,
  IconServer,
  IconShieldLock,
  IconUserCircle,
} from "@tabler/icons-react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams, useRouterState } from "@tanstack/react-router";
import { DropdownMenu, Tooltip } from "radix-ui";
import { useLayoutEffect, useRef } from "react";
import { signOut } from "../auth";
import { useProjectAccess } from "../lib/access";
import { ADMIN_NAVBAR, NAVBAR, type NavbarItem, navbarKey } from "../lib/nav";
import { meQuery, projectsQuery } from "../lib/queries";
import { Wordtype } from "./AuthBrand";
import { Gated } from "./Gated";
import { MenuContent, MenuItem, MenuLabel, MenuSep } from "./Popover";
import { Avatar, cx, ico } from "./ui";

function ProjectSwitcher({ slug }: { slug: string }) {
  const { data } = useQuery(projectsQuery);
  const current = data?.projects.find((p) => p.slug === slug);
  return (
    <DropdownMenu.Root>
      <DropdownMenu.Trigger className="nb-switch" aria-label="Switch project">
        <span className="nb-slash" aria-hidden="true">
          /
        </span>
        <span className="nm">{current?.name ?? slug}</span>
        <IconChevronDown {...ico} />
      </DropdownMenu.Trigger>
      <MenuContent align="start">
        <MenuLabel>Projects</MenuLabel>
        {data?.projects.map((p) => (
          <MenuItem key={p.slug} asChild current={p.slug === slug}>
            <Link to="/projects/$slug" params={{ slug: p.slug }}>
              <IconFolders {...ico} />
              <span>{p.name}</span>
              {p.role && <span className="r tag">{p.role}</span>}
            </Link>
          </MenuItem>
        ))}
        <MenuSep />
        <MenuItem asChild>
          <Link to="/projects/new">
            <IconFolderPlus {...ico} />
            New project
          </Link>
        </MenuItem>
      </MenuContent>
    </DropdownMenu.Root>
  );
}

function AccountMenu({ isAdmin }: { isAdmin: boolean }) {
  const { data: me } = useQuery(meQuery);
  const qc = useQueryClient();
  return (
    <DropdownMenu.Root>
      <DropdownMenu.Trigger className="nb-avatar" aria-label="Account menu">
        <Avatar login={me?.login ?? null} image={me?.image} />
      </DropdownMenu.Trigger>
      <MenuContent align="end">
        <div className="mh">
          <b>{me?.name}</b>
          <span className="sm faint">@{me?.login}</span>
        </div>
        <MenuSep />
        <MenuItem asChild>
          <Link to="/account">
            <IconUserCircle {...ico} />
            Account
          </Link>
        </MenuItem>
        <MenuItem asChild>
          <Link to="/docs">
            <IconBook {...ico} />
            Docs
          </Link>
        </MenuItem>
        {isAdmin && (
          <>
            <MenuSep />
            <MenuLabel>Platform admin</MenuLabel>
            <MenuItem asChild>
              <Link to="/admin/platform">
                <IconServer {...ico} />
                Platform
              </Link>
            </MenuItem>
            <MenuItem asChild>
              <Link to="/admin/access">
                <IconShieldLock {...ico} />
                Access rules
              </Link>
            </MenuItem>
            <MenuItem asChild>
              <Link to="/admin/system-backup">
                <IconDatabaseExport {...ico} />
                System backup
              </Link>
            </MenuItem>
            <MenuItem asChild>
              <Link to="/admin/audit">
                <IconHistory {...ico} />
                Platform audit
              </Link>
            </MenuItem>
          </>
        )}
        <MenuSep />
        <MenuItem
          onSelect={async () => {
            await signOut();
            qc.clear();
            window.location.assign("/signin");
          }}
        >
          <IconLogout {...ico} />
          Sign out
        </MenuItem>
      </MenuContent>
    </DropdownMenu.Root>
  );
}

const HREF: Record<NavbarItem["key"], (slug: string) => string> = {
  "admin-platform": () => "/admin/platform",
  "admin-backups": () => "/admin/system-backup",
  "admin-audit": () => "/admin/audit",
  "admin-access": () => "/admin/access",
  projects: () => "/projects",
  apps: (s) => `/projects/${encodeURIComponent(s)}`,
  db: (s) => `/projects/${encodeURIComponent(s)}/databases`,
  backups: (s) => `/projects/${encodeURIComponent(s)}/backups`,
};

/** The navbar items to show: the project ones only inside a project. */
export const navbarItems = (inProject: boolean, isAdmin = false): NavbarItem[] => [
  ...NAVBAR.filter((i) => inProject || !i.project),
  // Platform admin tabs: top level only, platform admins only (the API refuses the rest).
  ...(isAdmin && !inProject ? ADMIN_NAVBAR : []),
];

function NavLinks({ slug, isAdmin }: { slug?: string; isAdmin: boolean }) {
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const access = useProjectAccess(slug ?? "");
  const items = navbarItems(!!slug, isAdmin);
  const active = navbarKey(pathname);
  const wrap = useRef<HTMLDivElement>(null);
  const pill = useRef<HTMLDivElement>(null);
  const sig = items.map((i) => i.key).join();

  // Glide the highlight pill to the active item (translate and width). With reduced motion
  // the global rule in motion.css makes it jump. The first placement never animates.
  // biome-ignore lint/correctness/useExhaustiveDependencies: sig and pathname are the triggers
  useLayoutEffect(() => {
    const p = pill.current;
    const el = wrap.current?.querySelector<HTMLElement>("[data-on]");
    if (!p) return;
    if (!el) {
      p.style.opacity = "0";
      return;
    }
    p.style.width = `${el.offsetWidth}px`;
    p.style.transform = `translateX(${el.offsetLeft}px)`;
    p.style.opacity = "1";
    if (!p.dataset.placed) requestAnimationFrame(() => p.setAttribute("data-placed", "1"));
  }, [active, sig, pathname]);

  return (
    <div className="nb-links" ref={wrap}>
      <div className="nb-pill" ref={pill} aria-hidden="true" />
      {items.map((i) => {
        const on = i.key === active;
        // Locked only once /me has answered: neutral links while it loads (no lock flash).
        const locked = !!slug && !!i.action && !access.loading && !access.can(i.action);
        if (locked) {
          return (
            <Gated key={i.key} allowed={false} needs={access.needs(i.action ?? "")}>
              <span className="nb-link locked" aria-disabled="true">
                {i.label}
              </span>
            </Gated>
          );
        }
        return (
          <Link
            key={i.key}
            to={HREF[i.key](slug ?? "")}
            className={cx("nb-link", on && "on")}
            data-on={on ? "" : undefined}
            aria-current={on ? "page" : undefined}
          >
            {i.label}
          </Link>
        );
      })}
    </div>
  );
}

export function Navbar() {
  const { data: me } = useQuery(meQuery);
  const { slug } = useParams({ strict: false }) as { slug?: string };
  const inProject = slug && slug !== "new" ? slug : undefined;
  return (
    <Tooltip.Provider delayDuration={200}>
      <nav className="nb glass-nav" aria-label="Main">
        <Link to="/projects" className="nb-brand" aria-label="modulo, all projects">
          <Wordtype className="nb-word" />
        </Link>
        {inProject && <ProjectSwitcher slug={inProject} />}
        <span className="nb-sep" aria-hidden="true" />
        <NavLinks slug={inProject} isAdmin={!!me?.isPlatformAdmin} />
        <AccountMenu isAdmin={!!me?.isPlatformAdmin} />
      </nav>
    </Tooltip.Provider>
  );
}

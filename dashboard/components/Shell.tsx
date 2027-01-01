"use client";
import Link from "next/link";
import { usePathname } from "next/navigation";
import { useEffect, useRef } from "react";
import { EventsContext, useApi, useEventsState } from "@/lib/api";
import { help } from "@/lib/glossary";
import { ViewProvider, useView } from "@/lib/view";
import { Seg } from "@/components/ui";

type NavLink = {
  href: string; label: string; hint: string;
  watching?: boolean; // about everyone we watch: hidden in the real-money view
  tab?: string; icon?: Icon; // on phones: a bottom tab with this short label; the rest go under More
};

// Grouped by what a trader is trying to do, in the order they'd do it.
const groups: { title: string; links: NavLink[] }[] = [
  { title: "Results", links: [
    { href: "/", label: "Overview", hint: "How the paper copies are doing today", tab: "Overview", icon: "home" },
    { href: "/wallets", label: "Wallets", hint: "Every wallet we copy, ranked", watching: true, tab: "Wallets", icon: "list" },
    { href: "/calendar", label: "P&L calendar", hint: "Paper profit by day", tab: "Calendar", icon: "calendar" },
    { href: "/history", label: "P&L history", hint: "Real past results by day, yours or any trader's" },
    { href: "/trades", label: "Trade log", hint: "Their trades and our copies", watching: true },
    { href: "/other-coins", label: "Other coins", hint: "How the copied wallet does on coins priced in other tokens" },
  ] },
  { title: "Find & trade", links: [
    { href: "/discovery", label: "Discovery", hint: "New wallets found automatically", watching: true },
    { href: "/executor", label: "Auto-trader", hint: "Copies live wallets, with safety limits", tab: "Trader", icon: "bolt" },
  ] },
  { title: "System", links: [
    { href: "/health", label: "Health", hint: "Data feeds and services" },
    { href: "/guide", label: "How it works", hint: "Start here: what everything means" },
  ] },
];

type Health = { services?: { executor?: { data?: { mode?: string }; stale?: boolean } } };

export default function Shell({ children }: { children: React.ReactNode }) {
  const events = useEventsState();
  return (
    <EventsContext.Provider value={events}>
      <ViewProvider>
        <a className="skip" href="#main">Skip to content</a>
        <div className="shell">
          <Nav connected={events.connected} />
          <main className="main" id="main" tabIndex={-1}>{children}</main>
        </div>
      </ViewProvider>
    </EventsContext.Provider>
  );
}

function Nav({ connected }: { connected: boolean }) {
  const path = usePathname();
  const { view, setView, live } = useView();
  const shown = groups.map((g) => ({ ...g, links: g.links.filter((l) => view === "all" || !l.watching) })).filter((g) => g.links.length);
  const isActive = (href: string) => (href === "/" ? path === "/" : path.startsWith(href));
  return (
    <>
    <nav className="nav" aria-label="Main">
      <Link href="/" className="brand"><Logo />copytrade</Link>
      <ModeBadge />
      {live && (
        <div className="nav-view">
          <Seg value={view} onChange={setView} options={[
            { v: "real", label: "Real money", title: "Only your wallet and the wallets you copy" },
            { v: "all", label: "Everything", title: "Every wallet we watch, with paper copies" }]} />
        </div>
      )}
      <div className="nav-row">
        {shown.map((g) => (
          <div className="nav-group" key={g.title}>
            <div className="nav-title">{g.title}</div>
            {g.links.map((l) => (
              <Link key={l.href} href={l.href} className={isActive(l.href) ? "active" : ""} aria-current={isActive(l.href) ? "page" : undefined} title={l.hint}>
                {l.label}
              </Link>
            ))}
          </div>
        ))}
      </div>
      <Conn connected={connected} />
    </nav>
    <TabBar links={shown.flatMap((g) => g.links)} isActive={isActive} connected={connected} />
    </>
  );
}

function Conn({ connected }: { connected: boolean }) {
  return (
    <div className="conn" title="Live updates from the backend. Pages also refresh on their own.">
      <span className="dot" style={{ background: connected ? "var(--good)" : "var(--critical)" }} />
      {connected ? "Live updates on" : "Live updates offline"}
    </div>
  );
}

// The app icon's "c." (lib/logo.tsx), in the text color.
function Logo() {
  return (
    <svg width="24" height="24" viewBox="14 20 72 60" aria-hidden="true">
      <path d="M 59.56 34.44 A 22 22 0 1 0 59.56 65.56" fill="none" stroke="currentColor" strokeWidth="13" strokeLinecap="round" />
      <circle cx="78" cy="71.5" r="7" fill="currentColor" />
    </svg>
  );
}

// TabBar is the phone navigation: the main pages as tabs along the bottom, within
// thumb reach, and the rest in a sheet behind More.
function TabBar({ links, isActive, connected }: { links: NavLink[]; isActive: (href: string) => boolean; connected: boolean }) {
  const sheet = useRef<HTMLDialogElement>(null);
  const path = usePathname();
  useEffect(() => sheet.current?.close(), [path]);
  const tabs = links.filter((l) => l.tab);
  const more = links.filter((l) => !l.tab);
  const close = () => sheet.current?.close();
  return (
    <>
      {/* A tap on the dialog itself, not its content, is a tap on the backdrop. */}
      <dialog className="sheet" ref={sheet} aria-label="More pages" onClick={(e) => e.target === e.currentTarget && close()}>
        <nav aria-label="More pages">
          {more.map((l) => (
            <Link key={l.href} href={l.href} onClick={close} className={isActive(l.href) ? "active" : ""} aria-current={isActive(l.href) ? "page" : undefined}>
              <span>{l.label}</span><span className="muted">{l.hint}</span>
            </Link>
          ))}
        </nav>
        <Conn connected={connected} />
        <button type="button" className="btn" onClick={close}>Close</button>
      </dialog>
      <nav className="tabbar" aria-label="Main pages">
        {tabs.map((l) => (
          <Link key={l.href} href={l.href} className={isActive(l.href) ? "active" : ""} aria-current={isActive(l.href) ? "page" : undefined}>
            <TabIcon name={l.icon!} />{l.tab}
          </Link>
        ))}
        <button type="button" className={more.some((l) => isActive(l.href)) ? "active" : ""} aria-haspopup="dialog" onClick={() => sheet.current?.showModal()}>
          <TabIcon name="more" />More
        </button>
      </nav>
    </>
  );
}

type Icon = "home" | "calendar" | "bolt" | "list" | "more";

function TabIcon({ name }: { name: Icon }) {
  return (
    <svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      {name === "home" && <path d="M4 11.5 12 5l8 6.5V19a1 1 0 0 1-1 1h-4.5v-5h-5v5H5a1 1 0 0 1-1-1z" />}
      {name === "calendar" && <><rect x="4" y="5.5" width="16" height="14.5" rx="2" /><path d="M4 10h16M8.5 3.5v4M15.5 3.5v4" /></>}
      {name === "bolt" && <path d="M13 3 5.5 13.5H12L11 21l7.5-10.5H12z" />}
      {name === "list" && <path d="M9 7h11M9 12h11M9 17h11M4.5 7h.01M4.5 12h.01M4.5 17h.01" />}
      {name === "more" && <path strokeWidth="3" d="M5.5 12h.01M12 12h.01M18.5 12h.01" />}
    </svg>
  );
}

// ModeBadge keeps "is real money moving?" visible on every page, and admits when it can't tell.
function ModeBadge() {
  const { data, error } = useApi<Health>("health", 30000);
  const ex = data?.services?.executor;
  const mode = ex?.data?.mode;
  if (!mode && !error) return <div className="mode" role="status">&nbsp;</div>;
  const live = mode === "live";
  const unsure = !mode || error ? "Status unknown" : ex?.stale ? `${live ? "Live" : "Paper"} trader not responding` : null;
  return (
    <div className={`mode ${unsure ? "mode-down" : live ? "mode-live" : "mode-paper"}`} role="status"
      title={unsure ? "We can't reach the auto-trader, so we don't know what it is doing. See Health." : help(live ? "live" : "paper")}>
      <span className="dot" style={{ background: unsure || live ? "var(--critical)" : "var(--good)" }} />
      {unsure ?? (live ? "Live trading" : "Paper mode")}
    </div>
  );
}

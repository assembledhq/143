"use client";

import {
  Play,
  RefreshCw,
  LogOut,
  ChevronsUpDown,
  Search,
  PenSquare,
  Info,
  Copy,
  Check,
  Menu,
  X,
  Settings,
  MonitorPlay,
  ClipboardCheck,
  BookOpen,
  type LucideIcon,
} from "lucide-react";
import Link from "next/link";
import { usePathname, useRouter } from "next/navigation";
import { cn } from "@/lib/utils";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Button } from "@/components/ui/button";
import {
  Sheet,
  SheetClose,
  SheetContent,
  SheetTitle,
} from "@/components/ui/sheet";
import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from "@/components/ui/tooltip";
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "@/components/ui/popover";
import { useAuth } from "@/hooks/use-auth";
import { CodeReviewDraftsContext, useCodeReviewDraftSession } from "@/contexts/code-review-drafts";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { notify as toast } from "@/lib/notify";
import { queryKeys } from "@/lib/query-keys";
import { useCallback, useEffect, useRef, useState } from "react";
import { RepoContextSwitcher } from "@/components/repo-context-switcher";
import { OrgSwitcher } from "@/components/org-switcher";
import { CommandPalette } from "@/components/command-palette/command-palette";
import { SidebarSettingsSection } from "@/components/sidebar-settings-section";
import { CreateSessionDialog } from "@/components/create-session-dialog";
import { ResizeHandle } from "@/components/resize-handle";
import { usePersistedPanelWidth } from "@/hooks/use-persisted-panel-width";
import { Kbd } from "@/components/ui/kbd";

type SidebarUser = NonNullable<ReturnType<typeof useAuth>["user"]>;

// Skip drawer-close side effects when the user opens a link in a new tab/window
// (modifier or middle click). The current page hasn't changed for them, so the
// drawer should stay where it is.
function isPlainNavClick(e: React.MouseEvent): boolean {
  return (
    e.button === 0 &&
    !e.metaKey &&
    !e.ctrlKey &&
    !e.shiftKey &&
    !e.altKey
  );
}

const buildSha = process.env.NEXT_PUBLIC_BUILD_SHA || "dev";
const shortSha = buildSha === "dev" ? "dev" : buildSha.slice(0, 7);
const APP_SIDEBAR_DEFAULT_WIDTH = 236;
const APP_SIDEBAR_MIN_WIDTH = 56;
const APP_SIDEBAR_MAX_WIDTH = 300;
const APP_SIDEBAR_COLLAPSE_AT = 152;
const APP_SIDEBAR_STORAGE_KEY = "143:app-sidebar-width";

function prefetchAuthGateRouteData(queryClient: QueryClient, pathname: string): void {
  const sessionId = sessionDetailRouteId(pathname);
  if (!sessionId) return;

  void queryClient.prefetchQuery({
    queryKey: queryKeys.sessions.detail(sessionId),
    queryFn: () => api.sessions.get(sessionId),
  });
}

function VersionMenuItem() {
  const [copied, setCopied] = useState(false);

  const handleCopy = useCallback((e: Event) => {
    e.preventDefault();
    if (!navigator.clipboard) return;
    navigator.clipboard.writeText(buildSha).then(
      () => {
        setCopied(true);
        setTimeout(() => setCopied(false), 1500);
      },
      () => {},
    );
  }, []);

  return (
    <DropdownMenuItem
      onSelect={handleCopy}
      aria-label="Copy version SHA"
      className="gap-2 text-xs text-muted-foreground focus:text-muted-foreground"
    >
      <Info className="h-3.5 w-3.5 opacity-60" />
      <span className="flex-1">
        Version <span className="font-mono">{shortSha}</span>
      </span>
      {copied ? (
        <Check className="h-3.5 w-3.5 text-success" />
      ) : (
        <Copy className="h-3.5 w-3.5 opacity-60" />
      )}
    </DropdownMenuItem>
  );
}

type NavItem = {
  label: string;
  icon: LucideIcon;
  href: string;
};

const navItems: NavItem[] = [
  { label: "Sessions", icon: Play, href: "/sessions" },
  { label: "Code reviews", icon: ClipboardCheck, href: "/code-reviews" },
  { label: "Automations", icon: RefreshCw, href: "/automations" },
  { label: "Previews", icon: MonitorPlay, href: "/previews" },
];

type SidebarBodyProps = {
  variant: "desktop" | "mobile";
  user: SidebarUser;
  pathname: string;
  onPaletteOpen: () => void;
  onCreateSession: () => void;
  canCreateSession: boolean;
  onNavigate?: () => void;
  onLogout: () => void;
  collapsed?: boolean;
};

function SidebarBody({
  variant,
  user,
  pathname,
  onPaletteOpen,
  onCreateSession,
  canCreateSession,
  onNavigate,
  onLogout,
  collapsed = false,
}: SidebarBodyProps) {
  const isMobile = variant === "mobile";
  // Touch-friendly sizing on mobile: nav items ~44px tall, icon buttons 44×44.
  const navItemClasses = isMobile
    ? "py-3 text-sm"
    : "py-[7px] type-dense";
  const iconBtnClasses = isMobile ? "h-11 w-11" : "h-7 w-7";
  const iconSize = isMobile ? "h-5 w-5" : "h-4 w-4";

  return (
    <>
      {/* Header: org switcher + actions (+ close on mobile) */}
      <div
        className={cn(
          "relative flex items-center justify-between",
          isMobile ? "px-3 py-3" : "h-14 px-2",
          collapsed && "justify-center",
        )}
      >
        <div
          aria-hidden={collapsed || undefined}
          inert={collapsed || undefined}
          className={cn("flex items-center min-w-0 flex-1 transition-opacity duration-150", collapsed && "pointer-events-none absolute opacity-0")}
        >
          <OrgSwitcher userEmail={user?.email} />
        </div>
        {isMobile ? (
          <SheetClose asChild>
            <Button
              variant="ghost"
              size="icon-sm"
              className="h-9 w-9 rounded-md text-muted-foreground hover:bg-sidebar-accent hover:text-foreground"
              aria-label="Close navigation menu"
            >
              <X className="h-4 w-4" />
            </Button>
          </SheetClose>
        ) : (
          <TooltipProvider>
            <div className={cn("flex items-center gap-0.5", collapsed && "w-full justify-center")}>
              <Tooltip>
                <TooltipTrigger asChild>
                  <Button
                    variant="ghost"
                    size="icon"
                    onClick={onPaletteOpen}
                    className={cn(
                      iconBtnClasses,
                      "rounded-md text-muted-foreground hover:text-foreground hover:bg-sidebar-accent"
                    )}
                    aria-label="Search"
                  >
                    <Search className={iconSize} />
                  </Button>
                </TooltipTrigger>
                <TooltipContent side="bottom" sideOffset={4} className="flex items-center gap-1.5">
                  Search <Kbd variant="inverted">⌘K</Kbd>
                </TooltipContent>
              </Tooltip>
              {canCreateSession && !collapsed && (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button
                      variant="ghost"
                      size="icon"
                      onClick={onCreateSession}
                      className={cn(
                        iconBtnClasses,
                        "rounded-md text-muted-foreground hover:text-foreground hover:bg-sidebar-accent"
                      )}
                      aria-label="New session"
                    >
                      <PenSquare className={iconSize} />
                    </Button>
                  </TooltipTrigger>
                  <TooltipContent side="bottom" sideOffset={4}>New session</TooltipContent>
                </Tooltip>
              )}
            </div>
          </TooltipProvider>
        )}
      </div>

      {/* Navigation */}
      <nav className="relative flex-1 px-2 space-y-0.5 overflow-y-auto overflow-x-hidden">
        {navItems.map((item) => {
          const isActive = pathname === item.href || pathname.startsWith(item.href + "/");
          return (
            <Link
              key={item.href}
              href={item.href}
              title={collapsed ? item.label : undefined}
              onClick={onNavigate ? (e) => { if (isPlainNavClick(e)) onNavigate(); } : undefined}
              aria-current={isActive ? "page" : undefined}
              className={cn(
                "relative flex items-center gap-2.5 rounded-md px-2.5 font-medium transition-all duration-[175ms] active:bg-sidebar-accent",
                collapsed && "justify-center gap-0 px-0",
                navItemClasses,
                isActive
                  ? "bg-accent/65 text-foreground before:absolute before:inset-y-1.5 before:left-0 before:w-0.5 before:rounded-full before:bg-primary"
                  : "text-sidebar-foreground/70 hover:bg-sidebar-accent/60 hover:text-sidebar-foreground"
              )}
            >
              <item.icon className="h-4 w-4 shrink-0" />
              <span className={cn("flex-1 overflow-hidden whitespace-nowrap transition-[max-width,opacity] duration-150", collapsed ? "max-w-0 opacity-0" : "max-w-48 opacity-100")}>{item.label}</span>
            </Link>
          );
        })}
        <SidebarSettingsSection
          pathname={pathname}
          userRole={user?.role}
          onNavigate={onNavigate}
          variant={variant}
          collapsed={collapsed}
        />
      </nav>

      {/* Repo context switcher */}
      <div
        data-testid="repo-context-switcher-slot"
        className={cn("relative px-2 pb-1 border-t border-sidebar-border/70 pt-2 empty:hidden", collapsed && "hidden")}
      >
        <RepoContextSwitcher />
      </div>

      {/* User menu */}
      <div
        className={cn(
          "relative px-2 border-t border-sidebar-border/70 pt-2",
          isMobile ? "pb-[max(0.5rem,env(safe-area-inset-bottom))]" : "pb-1"
        )}
      >
        {user && (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button
                variant="ghost"
                size="sm"
                title={collapsed ? user.name : undefined}
                className={cn(
                  "w-full justify-start gap-2 rounded-md px-2.5 font-medium transition-all duration-150 text-sidebar-foreground/70 hover:bg-sidebar-accent hover:text-sidebar-foreground",
                  collapsed && "justify-center gap-0 px-0",
                  isMobile ? "h-11 text-sm" : "h-8 text-xs"
                )}
              >
                {user.avatar_url ? (
                  /* eslint-disable-next-line @next/next/no-img-element */
                  <img
                    src={user.avatar_url}
                    alt=""
                    className="h-5 w-5 rounded-full"
                  />
                ) : (
                  <div className="flex h-5 w-5 items-center justify-center rounded-full bg-muted text-xs font-medium">
                    {user.name?.[0]?.toUpperCase() ?? "?"}
                  </div>
                )}
                <span className={cn("truncate flex-1 text-left transition-[max-width,opacity] duration-150", collapsed ? "max-w-0 opacity-0" : "max-w-48 opacity-100")}>{user.name}</span>
                <ChevronsUpDown className={cn("h-3.5 w-3.5 shrink-0 opacity-40", collapsed && "hidden")} />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="start" side="top" className="w-48">
              <DropdownMenuItem asChild>
                <Link href="/docs">
                  <BookOpen className="h-4 w-4" />
                  Docs
                </Link>
              </DropdownMenuItem>
              <DropdownMenuItem onClick={onLogout}>
                <LogOut className="h-4 w-4" />
                Log out
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <VersionMenuItem />
            </DropdownMenuContent>
          </DropdownMenu>
        )}
      </div>
    </>
  );
}

type CompactSidebarRailProps = {
  user: SidebarUser;
  pathname: string;
  onPaletteOpen: () => void;
  onCreateSession: () => void;
  canCreateSession: boolean;
  onLogout: () => void;
};

function CompactSidebarRail({
  user,
  pathname,
  onPaletteOpen,
  onCreateSession,
  canCreateSession,
  onLogout,
}: CompactSidebarRailProps) {
  return (
    <TooltipProvider>
      <aside
        data-testid="app-sidebar-rail"
        className="hidden md:flex xl:hidden h-full w-14 shrink-0 flex-col items-center border-r border-sidebar-border bg-sidebar py-2"
        aria-label="Primary navigation"
      >
        <div data-testid="app-sidebar-rail-quick-actions" className="flex flex-col items-center gap-0.5">
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                variant="ghost"
                size="icon"
                onClick={onPaletteOpen}
                className="h-7 w-10 rounded-md text-muted-foreground hover:bg-sidebar-accent hover:text-foreground"
                aria-label="Search"
              >
                <Search className="h-4 w-4" />
              </Button>
            </TooltipTrigger>
            <TooltipContent side="right" sideOffset={8} className="flex items-center gap-1.5">
              Search <Kbd variant="inverted">⌘K</Kbd>
            </TooltipContent>
          </Tooltip>
          {canCreateSession && (
            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  variant="ghost"
                  size="icon"
                  onClick={onCreateSession}
                  className="h-7 w-10 rounded-md text-muted-foreground hover:bg-sidebar-accent hover:text-foreground"
                  aria-label="New session"
                >
                  <PenSquare className="h-4 w-4" />
                </Button>
              </TooltipTrigger>
              <TooltipContent side="right" sideOffset={8}>New session</TooltipContent>
            </Tooltip>
          )}
        </div>

        <nav className="mt-2 flex flex-1 flex-col items-center gap-0.5">
          {navItems.map((item) => {
            const isActive = pathname === item.href || pathname.startsWith(item.href + "/");
            return (
              <Tooltip key={item.href}>
                <TooltipTrigger asChild>
                  <Link
                    href={item.href}
                    aria-label={item.label}
                    aria-current={isActive ? "page" : undefined}
                    className={cn(
                      "relative flex h-[30px] w-10 items-center justify-center rounded-md transition-colors duration-150",
                      isActive
                        ? "bg-accent/65 text-foreground ring-1 ring-primary/15"
                        : "text-sidebar-foreground/70 hover:bg-sidebar-accent/60 hover:text-sidebar-foreground",
                  )}
                >
                  <item.icon className="h-4 w-4" />
                </Link>
              </TooltipTrigger>
                <TooltipContent side="right" sideOffset={8}>{item.label}</TooltipContent>
              </Tooltip>
            );
          })}
          <Tooltip>
            <TooltipTrigger asChild>
              <Link
                href="/settings"
                aria-label="Settings"
                aria-current={pathname.startsWith("/settings") ? "page" : undefined}
                className={cn(
                  "flex h-[30px] w-10 items-center justify-center rounded-md transition-colors duration-150",
                  pathname.startsWith("/settings")
                    ? "bg-accent/65 text-foreground ring-1 ring-primary/15"
                    : "text-sidebar-foreground/70 hover:bg-sidebar-accent/60 hover:text-sidebar-foreground",
                )}
              >
                <Settings className="h-4 w-4" />
              </Link>
            </TooltipTrigger>
            <TooltipContent side="right" sideOffset={8}>Settings</TooltipContent>
          </Tooltip>
        </nav>

        <Popover>
          <Tooltip>
            <TooltipTrigger asChild>
              <PopoverTrigger asChild>
                <Button
                  variant="ghost"
                  size="icon"
                  className="mt-1 h-10 w-10 rounded-md text-muted-foreground hover:bg-sidebar-accent hover:text-sidebar-accent-foreground"
                  aria-label="Open workspace menu"
                >
                  {user?.avatar_url ? (
                    /* eslint-disable-next-line @next/next/no-img-element */
                    <img
                      src={user.avatar_url}
                      alt=""
                      className="h-5 w-5 rounded-full"
                    />
                  ) : (
                    <span className="flex h-5 w-5 items-center justify-center rounded-full bg-muted text-xs font-medium">
                      {user?.name?.[0]?.toUpperCase() ?? "?"}
                    </span>
                  )}
                </Button>
              </PopoverTrigger>
            </TooltipTrigger>
            <TooltipContent side="right" sideOffset={8}>Workspace</TooltipContent>
          </Tooltip>
          <PopoverContent
            side="right"
            align="end"
            sideOffset={8}
            className="w-72 p-0"
          >
            <div className="space-y-3 p-3">
              <div className="space-y-1">
                <p className="px-1 text-xs font-medium text-muted-foreground">Workspace</p>
                <div className="rounded-md border border-border/60 bg-panel px-2 py-1.5">
                  <OrgSwitcher userEmail={user?.email} />
                </div>
              </div>
              <div className="rounded-md border border-border/60 bg-panel p-1">
                <RepoContextSwitcher />
              </div>
              <div className="border-t border-border/60 pt-2">
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="w-full justify-start gap-2 text-muted-foreground hover:text-foreground"
                  onClick={onLogout}
                >
                  <LogOut className="h-4 w-4" />
                  Log out
                </Button>
              </div>
            </div>
          </PopoverContent>
        </Popover>
      </aside>
    </TooltipProvider>
  );
}

type MobileTopBarProps = {
  onOpenMenu: () => void;
  onPaletteOpen: () => void;
  onCreateSession: () => void;
  canCreateSession: boolean;
  menuOpen: boolean;
};

// Returns the second path segment of a /sessions/<segment> route, or null
// for anything else (including /sessions/new). Shared by the loose UI check
// below and the strict prefetch guard so the route shape is parsed once.
function sessionDetailRouteSegment(pathname: string): string | null {
  const segments = pathname.split("/").filter(Boolean);
  if (segments.length !== 2 || segments[0] !== "sessions" || segments[1] === "new") return null;
  return segments[1];
}

function isSessionDetailRoute(pathname: string): boolean {
  return sessionDetailRouteSegment(pathname) !== null;
}

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

// Strict variant for session detail callers that need an API-safe id.
export function sessionDetailRouteId(pathname: string): string | null {
  const segment = sessionDetailRouteSegment(pathname);
  return segment !== null && UUID_RE.test(segment) ? segment : null;
}

function MobileTopBar({
  onOpenMenu,
  onPaletteOpen,
  onCreateSession,
  canCreateSession,
  menuOpen,
}: MobileTopBarProps) {
  return (
    <header className="md:hidden flex h-14 shrink-0 items-center gap-1 border-b border-sidebar-border bg-sidebar px-2">
      <Button
        variant="ghost"
        size="icon"
        onClick={onOpenMenu}
        aria-label="Open navigation menu"
        aria-expanded={menuOpen}
        className="h-11 w-11 rounded-md text-muted-foreground hover:text-foreground hover:bg-sidebar-accent"
      >
        <Menu className="h-5 w-5" />
      </Button>
      <div className="flex-1" />
      <Button
        variant="ghost"
        size="icon"
        onClick={onPaletteOpen}
        aria-label="Search"
        className="h-11 w-11 rounded-md text-muted-foreground hover:text-foreground hover:bg-sidebar-accent"
      >
        <Search className="h-5 w-5" />
      </Button>
      {canCreateSession && (
        <Button
          variant="ghost"
          size="icon"
          onClick={onCreateSession}
          aria-label="New session"
          className="h-11 w-11 rounded-md text-muted-foreground hover:text-foreground hover:bg-sidebar-accent"
        >
          <PenSquare className="h-5 w-5" />
        </Button>
      )}
    </header>
  );
}

export function AuthenticatedLayout({ children }: { children: React.ReactNode }) {
  const pathname = usePathname();
  const hideMobileTopBar = isSessionDetailRoute(pathname);
  const router = useRouter();
  const {
    user,
    isLoading,
    isFetching,
    isUnauthorized,
    isTransientError,
    refetchUser,
    logout,
  } = useAuth();
  const codeReviewDrafts = useCodeReviewDraftSession(user?.id, isUnauthorized);

  const [paletteOpen, setPaletteOpen] = useState(false);
  const [createOpen, setCreateOpen] = useState(false);
  const [mobileMenuOpen, setMobileMenuOpen] = useState(false);
  const queryClient = useQueryClient();
  const prefetchedPathRef = useRef<string | null>(null);
  useEffect(() => {
    // Keep auth-gate warming to explicit, idempotent query preloads. Rendering
    // route children here would also run mount effects and mutations before
    // auth/role gates settle.
    if (user || !isLoading) return;
    if (prefetchedPathRef.current === pathname) return;
    prefetchedPathRef.current = pathname;
    prefetchAuthGateRouteData(queryClient, pathname);
  }, [isLoading, pathname, queryClient, user]);
  const { width: appSidebarWidth, resizeBy: resizeAppSidebar, settle: settleAppSidebar } = usePersistedPanelWidth({
    storageKey: APP_SIDEBAR_STORAGE_KEY,
    defaultWidth: APP_SIDEBAR_DEFAULT_WIDTH,
    minWidth: APP_SIDEBAR_MIN_WIDTH,
    maxWidth: APP_SIDEBAR_MAX_WIDTH,
    collapseBelow: APP_SIDEBAR_COLLAPSE_AT,
  });
  const appSidebarCollapsed = appSidebarWidth < APP_SIDEBAR_COLLAPSE_AT;
  const [isResizingAppSidebar, setIsResizingAppSidebar] = useState(false);
  const handleAppSidebarResizeStart = useCallback(() => setIsResizingAppSidebar(true), []);
  const handleAppSidebarResizeEnd = useCallback(() => {
    setIsResizingAppSidebar(false);
    settleAppSidebar();
  }, [settleAppSidebar]);

  // Global Cmd+K / Ctrl+K shortcut
  useEffect(() => {
    const handler = (e: KeyboardEvent) => {
      if (e.key === "k" && (e.metaKey || e.ctrlKey)) {
        e.preventDefault();
        setPaletteOpen((prev) => !prev);
      }
    };
    document.addEventListener("keydown", handler);
    return () => document.removeEventListener("keydown", handler);
  }, []);

  // Sync the drawer to the URL: any pathname change closes it. Direct nav-link
  // taps already call onNavigate for instant feedback, but indirect navigation
  // (org switcher, repo switcher, programmatic router.push) wouldn't otherwise
  // dismiss the drawer. The effect runs after a confirmed external (URL) state
  // change, which is the canonical use case the lint rule exempts.
  // eslint-disable-next-line react-hooks/set-state-in-effect
  useEffect(() => { setMobileMenuOpen(false); }, [pathname]);

  const handlePaletteOpen = useCallback(() => {
    setPaletteOpen(true);
    setMobileMenuOpen(false);
  }, []);
  const handleCreateSessionOpen = useCallback(() => {
    if (user?.role === "viewer") return;
    setCreateOpen(true);
    setMobileMenuOpen(false);
  }, [user?.role]);
  const handleOpenMobileMenu = useCallback(() => setMobileMenuOpen(true), []);
  const handleCloseMobileMenu = useCallback(() => setMobileMenuOpen(false), []);

  useEffect(() => {
    // Only redirect on a confirmed 401. Transient network errors (5xx during
    // a rolling deploy, offline blips) leave isAuthenticated false but must
    // not kick the user to /login — the query will retry and recover.
    if (!isLoading && isUnauthorized) {
      router.replace("/login");
    }
  }, [isLoading, isUnauthorized, router]);

  useEffect(() => {
    const searchParams = new URLSearchParams(window.location.search);
    const joinedOrg = searchParams.get("joined_org");
    const joinedVia = searchParams.get("joined_via");
    if (!joinedOrg || (joinedVia !== "github_org" && joinedVia !== "domain")) {
      return;
    }
    const orgName = searchParams.get("joined_org_name") || "your team";
    const githubOrg = searchParams.get("github_org");
    if (joinedVia === "github_org") {
      toast.success(
        `You've joined ${orgName} because you're a member of the ${githubOrg || "connected"} GitHub organization.`,
        { duration: 8000 },
      );
    } else {
      toast.success(`You've joined ${orgName} because your email domain is verified.`, {
        duration: 8000,
      });
    }
    const next = new URLSearchParams(searchParams.toString());
    next.delete("joined_org");
    next.delete("joined_via");
    next.delete("joined_org_name");
    next.delete("github_org");
    const qs = next.toString();
    router.replace(qs ? `${pathname}?${qs}` : pathname);
  }, [pathname, router]);

  // Show the loading skeleton while the initial /me call is in flight OR
  // while retries are still in progress without a cached user. Confirmed
  // 401s fall through to the redirect path; exhausted non-401 retries fall
  // through to the error UI below.
  const showLoadingSkeleton =
    !user && !isUnauthorized && !isTransientError && isLoading;

  if (!user && isTransientError) {
    return (
      <div
        role="alert"
        aria-live="polite"
        className="flex h-dvh items-center justify-center bg-background px-6"
      >
        <div className="max-w-sm text-center space-y-4">
          <h2 className="text-base font-semibold text-foreground">
            Can&apos;t reach the server
          </h2>
          <p className="text-sm text-muted-foreground">
            We couldn&apos;t load your session. This usually clears up on its own
            during a deploy.
          </p>
          <Button
            variant="outline"
            size="sm"
            disabled={isFetching}
            onClick={() => {
              void refetchUser();
            }}
          >
            {isFetching ? "Retrying…" : "Try again"}
          </Button>
        </div>
      </div>
    );
  }

  if (showLoadingSkeleton) {
    return (
      <div className="fixed inset-0 flex h-dvh overflow-hidden overscroll-none bg-background">
        {/* Compact rail placeholder — holds space between md and xl so no layout shift on load */}
        <div className="hidden md:flex xl:hidden h-full w-14 shrink-0 flex-col items-center border-r border-sidebar-border bg-sidebar py-2" />
        <aside
          data-testid="app-sidebar"
          style={{ "--app-sidebar-w": `${appSidebarWidth}px` } as React.CSSProperties}
          className={cn(
            "hidden xl:flex bg-sidebar border-r border-sidebar-border flex-col w-[var(--app-sidebar-w)] overflow-hidden",
            !isResizingAppSidebar && "transition-[width] duration-150 ease-out"
          )}
        >
          <div className="px-4 py-4">
            <div className="h-5 w-20 rounded bg-muted animate-pulse" />
          </div>
          <nav className="flex-1 px-2 space-y-0.5">
            {Array.from({ length: 3 }).map((_, i) => (
              <div key={i} className="flex items-center gap-2.5 px-2.5 py-2">
                <div className="h-4 w-4 rounded bg-muted animate-pulse" />
                <div className="h-3.5 rounded bg-muted animate-pulse" style={{ width: `${60 + i * 12}px` }} />
              </div>
            ))}
          </nav>
          <div className="px-2 pb-3">
            <div className="flex items-center gap-2 px-2.5 py-2">
              <div className="h-5 w-5 rounded-full bg-muted animate-pulse" />
              <div className="h-3.5 w-20 rounded bg-muted animate-pulse" />
            </div>
          </div>
        </aside>
        <div className="hidden xl:block">
          <ResizeHandle
            onResize={resizeAppSidebar}
            onResizeStart={handleAppSidebarResizeStart}
            onResizeEnd={handleAppSidebarResizeEnd}
            testId="app-sidebar-resize-handle"
          />
        </div>
        <div className="flex flex-1 min-w-0 flex-col">
          <header className="md:hidden flex h-14 items-center gap-2 border-b border-sidebar-border bg-sidebar px-3">
            <div className="h-6 w-6 rounded bg-muted animate-pulse" />
            <div className="ml-auto h-6 w-6 rounded bg-muted animate-pulse" />
            <div className="h-6 w-6 rounded bg-muted animate-pulse" />
          </header>
          <main className="flex-1 overflow-auto overscroll-contain bg-background">
            <div className="max-w-none px-4 sm:px-6 lg:px-10 py-5 sm:py-6 space-y-4">
              <div className="h-7 w-40 rounded bg-muted animate-pulse" />
              <div className="space-y-3">
                <div className="h-4 w-full rounded bg-muted animate-pulse" />
                <div className="h-4 w-3/4 rounded bg-muted animate-pulse" />
              </div>
              <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-4">
                {Array.from({ length: 3 }).map((_, i) => (
                  <div key={i} className="h-24 rounded-lg border border-border bg-muted/30 animate-pulse" />
                ))}
              </div>
            </div>
          </main>
        </div>
      </div>
    );
  }

  if (isUnauthorized || !user) {
    return null;
  }

  const canCreateSession = user.role !== "viewer";

  return (
    <div className="fixed inset-0 flex h-dvh overflow-hidden overscroll-none bg-background">
      {/* Desktop sidebar (md and up) */}
      <CompactSidebarRail
        user={user}
        pathname={pathname}
        onPaletteOpen={handlePaletteOpen}
        onCreateSession={handleCreateSessionOpen}
        canCreateSession={canCreateSession}
        onLogout={logout}
      />
      <aside
        data-testid="app-sidebar"
        style={{ "--app-sidebar-w": `${appSidebarWidth}px` } as React.CSSProperties}
        className={cn(
          "hidden xl:flex bg-sidebar border-r border-sidebar-border flex-col relative w-[var(--app-sidebar-w)] overflow-hidden",
          // Animate width only when settling/collapsing, not while the pointer is
          // driving the width directly — otherwise the edge lags behind the cursor.
          !isResizingAppSidebar && "transition-[width] duration-150 ease-out"
        )}
        data-collapsed={appSidebarCollapsed ? "true" : "false"}
      >
        <SidebarBody
          variant="desktop"
          user={user}
          pathname={pathname}
          onPaletteOpen={handlePaletteOpen}
          onCreateSession={handleCreateSessionOpen}
          canCreateSession={canCreateSession}
          onLogout={logout}
          collapsed={appSidebarCollapsed}
        />
      </aside>
      <div className="hidden xl:block">
        <ResizeHandle
          onResize={resizeAppSidebar}
          onResizeStart={handleAppSidebarResizeStart}
          onResizeEnd={handleAppSidebarResizeEnd}
          testId="app-sidebar-resize-handle"
        />
      </div>

      {/* Mobile drawer (below md) */}
      <Sheet open={mobileMenuOpen} onOpenChange={setMobileMenuOpen}>
        <SheetContent
          side="left"
          hideCloseButton
          aria-describedby={undefined}
          className="w-[min(85vw,320px)] p-0 bg-sidebar border-r border-sidebar-border flex flex-col gap-0"
        >
          <SheetTitle className="sr-only">Navigation</SheetTitle>
          <SidebarBody
            variant="mobile"
            user={user}
            pathname={pathname}
            onPaletteOpen={handlePaletteOpen}
            onCreateSession={handleCreateSessionOpen}
            canCreateSession={canCreateSession}
            onNavigate={handleCloseMobileMenu}
            onLogout={logout}
          />
        </SheetContent>
      </Sheet>

      <div className="flex min-w-0 flex-1 flex-col">
        {!hideMobileTopBar ? (
          <MobileTopBar
            menuOpen={mobileMenuOpen}
            onOpenMenu={handleOpenMobileMenu}
            onPaletteOpen={handlePaletteOpen}
            onCreateSession={handleCreateSessionOpen}
            canCreateSession={canCreateSession}
          />
        ) : null}
        <main className="flex-1 overflow-auto overscroll-contain bg-background relative flex flex-col">
          <div className="relative max-w-none px-4 sm:px-6 lg:px-10 py-5 sm:py-6 flex-1 min-h-0">
            <CodeReviewDraftsContext.Provider value={codeReviewDrafts}>
              {children}
            </CodeReviewDraftsContext.Provider>
          </div>
        </main>
      </div>

      {user && (
        <CommandPalette
          open={paletteOpen}
          onOpenChange={setPaletteOpen}
          userRole={user.role}
          logout={logout}
        />
      )}
      {canCreateSession && <CreateSessionDialog open={createOpen} onOpenChange={setCreateOpen} />}
    </div>
  );
}

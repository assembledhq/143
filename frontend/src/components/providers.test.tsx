import { renderWithProviders, screen, waitFor } from "@/test/test-utils";
import { act, fireEvent, render } from "@testing-library/react";
import { QueryClient, useQuery, useQueryClient } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { useSyncExternalStore } from "react";
import { http, HttpResponse } from "msw";
import { Button } from "@/components/ui/button";
import { useOrgSettingsAutosave } from "@/hooks/use-org-settings-autosave";
import { api } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";
import { server } from "@/test/mocks/server";
import { ACTIVE_ORG_CHANGED_EVENT, getActiveOrgId, setActiveOrgId, subscribeActiveOrg } from "@/lib/active-org";
import { Providers, shouldRetryQuery } from "./providers";

function QueryDefaultsProbe() {
  const queryClient = useQueryClient();
  const queries = queryClient.getDefaultOptions().queries;
  return (
    <output aria-label="query defaults">
      {JSON.stringify({
        staleTime: queries?.staleTime,
        gcTime: queries?.gcTime,
        refetchOnWindowFocus: queries?.refetchOnWindowFocus,
      })}
    </output>
  );
}

// Records the QueryClient instance the provider hands down on every render so a
// test can detect when the provider swaps it.
function ClientProbe({ onClient }: { onClient: (client: QueryClient) => void }) {
  onClient(useQueryClient());
  return null;
}

describe("Providers", () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      writable: true,
      value: vi.fn().mockImplementation((query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addListener: vi.fn(),
        removeListener: vi.fn(),
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        dispatchEvent: vi.fn(),
      })),
    });
  });

  it("sets app-wide query freshness defaults", () => {
    renderWithProviders(
      <Providers>
        <QueryDefaultsProbe />
      </Providers>,
    );

    expect(screen.getByLabelText("query defaults")).toHaveTextContent(
      JSON.stringify({
        staleTime: 30_000,
        gcTime: 10 * 60_000,
        refetchOnWindowFocus: false,
      }),
    );
  });

  it("does not retry deterministic client errors", () => {
    expect(shouldRetryQuery(0, { status: 403 })).toBe(false);
    expect(shouldRetryQuery(1, { status: 404 })).toBe(false);
  });

  it("does not retry a successful fallback response that revoked the workspace", async () => {
    setActiveOrgId("org-a");
    server.use(http.get("/api/v1/code-review-policies", () =>
      HttpResponse.json({ data: {} }, { headers: { "X-Org-Membership-Revoked": "1" } }),
    ));
    const error = await api.codeReviews.getPolicy().catch((error: unknown) => error);
    expect(error).toMatchObject({ code: "ORG_MEMBERSHIP_REVOKED", status: 200, organizationMembershipRevoked: true });
    expect(shouldRetryQuery(0, error)).toBe(false);
  });

  it("retries transient query errors only within the app retry budget", () => {
    expect(shouldRetryQuery(0, { status: 500 })).toBe(true);
    expect(shouldRetryQuery(1, new Error("network reset"))).toBe(true);
    expect(shouldRetryQuery(2, new Error("network reset"))).toBe(false);
  });

  it("swaps in a fresh query client when the active org switches, clearing the old one", async () => {
    window.sessionStorage.setItem("active_org_id", "org-a");
    const clients: QueryClient[] = [];
    render(
      <Providers>
        <ClientProbe onClient={(c) => clients.push(c)} />
      </Providers>,
    );
    const first = clients[clients.length - 1];
    first.setQueryData(["sessions"], ["cached-for-org-a"]);

    act(() => {
      window.sessionStorage.setItem("active_org_id", "org-b");
      window.dispatchEvent(new CustomEvent(ACTIVE_ORG_CHANGED_EVENT));
    });

    await waitFor(() => {
      expect(clients[clients.length - 1]).not.toBe(first);
    });
    // The discarded client is cleared immediately rather than left pinned alive
    // by its gcTime timers, so org-A data can't linger after the switch.
    expect(first.getQueryData(["sessions"])).toBeUndefined();
  });

  it.each([
    { activeOrg: "org-a", caller: "autosave" },
    { activeOrg: "org-b", caller: "autosave" },
    { activeOrg: "org-a", caller: "direct" },
    { activeOrg: "org-b", caller: "direct" },
  ])("refreshes a $caller save only for its active workspace ($activeOrg)", async ({ activeOrg, caller }) => {
    let release!: () => void;
    const pending = new Promise<void>((resolve) => { release = resolve; });
    const reads: string[] = [];
    let patchStarted = false;
    const directCompleted = vi.fn();
    let nameA = "Original A";
    server.use(
      http.get("/api/v1/settings", ({ request }) => {
        const org = request.headers.get("X-Active-Org-ID")!;
        reads.push(org);
        return HttpResponse.json({ data: { id: org, name: org === "org-a" ? nameA : "Original B", settings: {} } });
      }),
      http.patch("/api/v1/settings", async ({ request }) => {
        const org = request.headers.get("X-Active-Org-ID");
        const { name } = await request.json() as { name: string };
        patchStarted = true;
        await pending;
        nameA = name;
        return HttpResponse.json({ data: { id: org, name, settings: {} } });
      }),
    );

    function SettingsProbe() {
      const { save } = useOrgSettingsAutosave();
      const settings = useQuery({ queryKey: queryKeys.settings.all, queryFn: api.settings.get });
      return (
        <>
          <output aria-label="workspace name">{settings.data?.data.name}</output>
          <Button onClick={() => {
            if (caller === "autosave") {
              save({ name: "Saved A" });
            } else {
              void api.settings.update({ name: "Saved A" }).then(directCompleted);
            }
          }}>Rename workspace</Button>
        </>
      );
    }

    function SettingsVisit() {
      const org = useSyncExternalStore(subscribeActiveOrg, getActiveOrgId, getActiveOrgId);
      // The real workspace switch navigates away from settings. Remount the
      // probe to represent opening the settings page in each visit.
      return <SettingsProbe key={org} />;
    }

    const clients: QueryClient[] = [];
    setActiveOrgId("org-a");
    try {
      render(
        <Providers>
          <ClientProbe onClient={(client) => clients.push(client)} />
          <SettingsVisit />
        </Providers>,
      );
      const display = () => screen.getByLabelText("workspace name");
      await waitFor(() => expect(display()).toHaveTextContent("Original A"));
      const initialClient = clients.at(-1)!;
      fireEvent.click(screen.getByRole("button", { name: "Rename workspace" }));
      await waitFor(() => expect(patchStarted).toBe(true));
      act(() => setActiveOrgId("org-b"));
      await waitFor(() => expect(display()).toHaveTextContent("Original B"));
      if (activeOrg === "org-a") {
        act(() => setActiveOrgId("org-a"));
        await waitFor(() => expect(display()).toHaveTextContent("Original A"));
      }
      expect(clients.at(-1)).not.toBe(initialClient);

      await act(async () => release());
      if (caller === "autosave") {
        await waitFor(() => expect(initialClient.getQueryData(queryKeys.settings.all)).toMatchObject({ data: { name: "Saved A" } }));
      } else {
        await waitFor(() => expect(directCompleted).toHaveBeenCalledTimes(1));
      }
      await waitFor(() => expect(display()).toHaveTextContent(activeOrg === "org-a" ? "Saved A" : "Original B"));
      expect(reads).toEqual(activeOrg === "org-a" ? ["org-a", "org-b", "org-a", "org-a"] : ["org-a", "org-b"]);
    } finally {
      release();
      for (const client of new Set(clients)) client.clear();
    }
  });

  it("keeps the warm cache on first-load adoption (null → org) instead of refetching", () => {
    // Fresh tab: nothing pinned at mount, so the provider's baseline is null.
    const clients: QueryClient[] = [];
    render(
      <Providers>
        <ClientProbe onClient={(c) => clients.push(c)} />
      </Providers>,
    );
    const first = clients[clients.length - 1];
    first.setQueryData(["sessions"], ["warm"]);

    act(() => {
      window.sessionStorage.setItem("active_org_id", "org-a");
      window.dispatchEvent(new CustomEvent(ACTIVE_ORG_CHANGED_EVENT));
    });

    // No swap: the adopted org is the one header-less queries already resolved
    // against via last_org_id, so the cache is correct — recreating it would
    // only discard good data and force a needless refetch.
    expect(clients[clients.length - 1]).toBe(first);
    expect(first.getQueryData(["sessions"])).toEqual(["warm"]);
  });
});

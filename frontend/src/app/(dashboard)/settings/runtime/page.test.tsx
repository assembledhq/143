import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, fireEvent } from "@testing-library/react";
import {
  renderWithProviders,
  screen,
  waitFor,
  within,
  userEvent,
} from "@/test/test-utils";
import { http, HttpResponse } from "msw";
import { server } from "@/test/mocks/server";
import { Providers } from "@/components/providers";
import RuntimeSettingsPage from "./page";
import { getActiveOrgId, setActiveOrgId } from "@/lib/active-org";

const {
  settingsGetMock,
  settingsUpdateMock,
  settingsHasPendingWriteMock,
  settingsNetworkStatusMock,
  settingsRuntimeStatusMock,
  auditLogsListMock,
  teamListMembersMock,
} = vi.hoisted(() => ({
  settingsGetMock: vi.fn(),
  settingsUpdateMock: vi.fn(),
  settingsHasPendingWriteMock: vi.fn(),
  settingsNetworkStatusMock: vi.fn(),
  settingsRuntimeStatusMock: vi.fn(),
  auditLogsListMock: vi.fn().mockResolvedValue({ data: [], meta: {} }),
  teamListMembersMock: vi.fn().mockResolvedValue({ data: [], meta: {} }),
}));

vi.mock("@/lib/api", () => ({
  api: {
    settings: {
      get: settingsGetMock,
      update: settingsUpdateMock,
      hasPendingWrite: settingsHasPendingWriteMock,
      getNetworkStatus: settingsNetworkStatusMock,
      getRuntimeStatus: settingsRuntimeStatusMock,
    },
    auditLogs: {
      list: auditLogsListMock,
    },
    team: {
      listMembers: teamListMembersMock,
    },
  },
}));

describe("RuntimeSettingsPage", () => {
  let previousOrg: string | null;
  async function openSessionLifecycleControls(user = userEvent.setup()) {
    await user.click(
      await screen.findByRole("button", {
        name: "Show session lifecycle controls",
      }),
    );
    return user;
  }

  beforeEach(() => {
    previousOrg = getActiveOrgId();
    setActiveOrgId("org-1");
    settingsGetMock.mockReset();
    settingsUpdateMock.mockReset();
    settingsHasPendingWriteMock.mockReset();
    settingsNetworkStatusMock.mockReset();
    settingsRuntimeStatusMock.mockReset();
    auditLogsListMock.mockReset();
    auditLogsListMock.mockResolvedValue({ data: [], meta: {} });
    teamListMembersMock.mockReset();
    teamListMembersMock.mockResolvedValue({ data: [], meta: {} });
    settingsGetMock.mockResolvedValue({
      data: {
        id: "org-1",
        name: "Test Org",
        settings: {
          max_concurrent_runs: 5,
          max_session_duration_seconds: 1500,
          preview_max_previews_per_user: 7,
          coding_agent_tab_tools_enabled: false,
          sandbox_network: { static_egress_enabled: true },
          sandbox_lifecycle: {
            completed_session_retention_minutes: 120,
            idle_preview_ttl_minutes: 300,
            preview_holds_sandbox: false,
          },
          sandbox_resources: {
            agent_default_tier: "standard",
            preview_default_tier: "small",
            allow_repo_resource_requests: false,
            preview_max_tier: "large",
            preview_max_cpu_millis: 1500,
            preview_max_memory_mib: 4096,
            preview_max_ephemeral_disk_mib: 6144,
          },
        },
        created_at: "2026-05-01T12:00:00Z",
        updated_at: "2026-05-01T12:00:00Z",
      },
    });
    settingsUpdateMock.mockResolvedValue({
      data: {
        id: "org-1",
        name: "Test Org",
        settings: {},
        created_at: "2026-05-01T12:00:00Z",
        updated_at: "2026-05-06T15:30:00Z",
      },
    });
    settingsNetworkStatusMock.mockResolvedValue({
      data: {
        static_egress_available: true,
        static_egress_enabled: true,
        static_egress_public_ip: "203.0.113.10",
      },
    });
    settingsRuntimeStatusMock.mockResolvedValue({
      data: {
        static_egress: {
          available: true,
          enabled: true,
          public_ip: "203.0.113.10",
        },
        capacity: {
          state: "limited",
          active_agent_runs: 4,
          max_concurrent_agent_runs: 5,
          active_previews: 3,
          max_previews_per_user: 7,
          fleet: {
            telemetry_available: true,
            workers: 2,
            max_sandboxes: 8,
          },
        },
      },
    });
  });

  afterEach(() => {
    act(() => setActiveOrgId(previousOrg));
  });

  it.each(["blur", "debounce", "earlier visit only", "return refresh only"])("persists the latest timeout when the workspace returns during a save (%s)", async (commit) => {
    vi.stubGlobal("matchMedia", vi.fn(() => ({
      matches: false, addListener: vi.fn(), removeListener: vi.fn(), addEventListener: vi.fn(), removeEventListener: vi.fn(),
    })));
    const { api } = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
    settingsGetMock.mockImplementation(api.settings.get);
    settingsUpdateMock.mockImplementation(api.settings.update);
    settingsHasPendingWriteMock.mockImplementation(api.settings.hasPendingWrite);
    let finishFirst!: () => void;
    let finishSecond!: () => void;
    const first = new Promise<void>((resolve) => { finishFirst = resolve; });
    const second = new Promise<void>((resolve) => { finishSecond = resolve; });
    let finishRefresh!: () => void;
    const refresh = new Promise<void>((resolve) => { finishRefresh = resolve; });
    let refreshStarted = false;
    let seconds = 3600;
    const writes: number[] = [];
    server.use(
      http.get("/api/v1/settings", async ({ request }) => {
        const id = request.headers.get("X-Active-Org-ID");
        const readSeconds = id === "org-1" ? seconds : 1800;
        if (commit === "return refresh only" && id === "org-1" && readSeconds === 7200) {
          refreshStarted = true;
          await refresh;
        }
        return HttpResponse.json({ data: { id, settings: { max_session_duration_seconds: readSeconds } } });
      }),
      http.patch("/api/v1/settings", async ({ request }) => {
        expect(request.headers.get("X-Active-Org-ID")).toBe("org-1");
        const body = await request.json() as { settings: { max_session_duration_seconds: number } };
        writes.push(body.settings.max_session_duration_seconds);
        if (writes.length === 1) await first;
        if (writes.length === 2) await second;
        seconds = body.settings.max_session_duration_seconds;
        return HttpResponse.json({ data: { id: "org-1", settings: body.settings } });
      }),
    );
    const field = () => screen.getByLabelText("Maximum session length");
    const edit = (value: string) => fireEvent.change(field(), { target: { value } });
    try {
      const page = (org: string) => <Providers><RuntimeSettingsPage key={org} /></Providers>;
      const view = renderWithProviders(page("org-1"));
      await openSessionLifecycleControls();
      await waitFor(() => expect(field()).toHaveValue(60));
      edit("120");
      fireEvent.blur(field());
      await waitFor(() => expect(writes).toEqual([7200]));
      act(() => setActiveOrgId("org-2"));
      view.rerender(page("org-2"));
      await openSessionLifecycleControls();
      await waitFor(() => expect(field()).toHaveValue(30));
      act(() => setActiveOrgId("org-1"));
      view.rerender(page("org-1"));
      await openSessionLifecycleControls();
      await waitFor(() => expect(field()).toHaveValue(60));
      if (commit === "earlier visit only" || commit === "return refresh only") {
        if (commit === "return refresh only") {
          finishFirst();
          await waitFor(() => expect(refreshStarted).toBe(true));
        }
        edit("6");
        edit("60");
        fireEvent.blur(field());
        finishFirst();
        await waitFor(() => expect(writes).toEqual([7200, 3600]));
        finishSecond();
        await waitFor(() => expect(seconds).toBe(3600));
        return;
      }
      edit("2");
      fireEvent.blur(field());
      await waitFor(() => expect(settingsUpdateMock).toHaveBeenCalledTimes(2));
      finishFirst();
      await waitFor(() => expect(writes).toEqual([7200, 120]));
      await waitFor(() => expect(field()).toHaveValue(120));
      edit("12");
      edit("120");
      if (commit === "blur") fireEvent.blur(field());
      else await act(() => new Promise<void>((resolve) => setTimeout(resolve, 450)));
      finishSecond();
      await waitFor(() => expect(writes).toEqual([7200, 120, 7200]));
      expect(seconds).toBe(7200);
    } finally {
      finishRefresh();
      finishFirst();
      finishSecond();
    }
  });

  it("opens the controls only after the tab has selected its workspace", async () => {
    setActiveOrgId(null);
    renderWithProviders(<RuntimeSettingsPage />);
    expect(screen.getByText("Selecting workspace before loading sandbox settings…")).toBeVisible();
    expect(screen.queryByLabelText("Concurrent agent runs")).not.toBeInTheDocument();
    expect(settingsGetMock).not.toHaveBeenCalled();
    act(() => setActiveOrgId("org-1"));
    await waitFor(() => expect(screen.getByLabelText("Static egress IP")).toBeChecked());
    await userEvent.click(screen.getByLabelText("Static egress IP"));
    await waitFor(() => expect(settingsUpdateMock).toHaveBeenCalledExactlyOnceWith({
      settings: { sandbox_network: { static_egress_enabled: false } },
    }));
  });

  it("shows advisory fleet capacity next to the concurrent agent runs range", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    expect(
      await screen.findByText(
        "Range 1-100 · Fleet capacity: 8 sandboxes across 2 workers",
      ),
    ).toBeInTheDocument();
    expect(
      screen.queryByText(/Exceeds current fleet capacity/),
    ).not.toBeInTheDocument();
  });

  it("warns without clamping when the org quota exceeds fleet capacity", async () => {
    settingsGetMock.mockResolvedValue({
      data: {
        id: "org-1",
        name: "Test Org",
        settings: { max_concurrent_runs: 12 },
        created_at: "2026-05-01T12:00:00Z",
        updated_at: "2026-05-01T12:00:00Z",
      },
    });

    renderWithProviders(<RuntimeSettingsPage />);

    const warning = await screen.findByText(
      "Exceeds current fleet capacity (8 sandboxes, shared with previews and other organizations). Runs above that will queue for a sandbox.",
    );
    expect(warning).toHaveAttribute("id", "max-concurrent-runs-warning");
    const input = screen.getByLabelText("Concurrent agent runs");
    expect(input).toHaveValue(12);
    expect(input).toHaveAttribute(
      "aria-describedby",
      "max-concurrent-runs-warning",
    );
    expect(settingsUpdateMock).not.toHaveBeenCalled();
  });

  it("omits fleet capacity when no fresh worker reports telemetry", async () => {
    const runtimeStatus = Promise.resolve({
      data: {
        static_egress: { available: true, enabled: true },
        capacity: {
          state: "normal",
          active_agent_runs: 0,
          max_concurrent_agent_runs: 5,
          active_previews: 0,
          max_previews_per_user: 7,
          fleet: {
            telemetry_available: false,
            workers: 0,
            max_sandboxes: 0,
          },
        },
      },
    });
    settingsRuntimeStatusMock.mockReturnValue(runtimeStatus);

    renderWithProviders(<RuntimeSettingsPage />);

    // Wait for the runtime status response to be applied, so the assertions
    // below cover the resolved state rather than the loading state.
    await waitFor(() => expect(settingsRuntimeStatusMock).toHaveBeenCalled());
    await act(async () => {
      await runtimeStatus;
    });
    expect(await screen.findByText("Range 1-100")).toBeInTheDocument();
    expect(screen.queryByText(/Fleet capacity/)).not.toBeInTheDocument();
    expect(
      screen.queryByText(/Exceeds current fleet capacity/),
    ).not.toBeInTheDocument();
  });

  it("renders shared sandbox runtime policy sections with existing settings", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    expect(
      await screen.findByRole("heading", { name: "Sandboxes" }),
    ).toBeInTheDocument();
    expect(
      screen.getByText(
        "Configure sandbox networking, capacity, and lifecycle defaults.",
      ),
    ).toBeInTheDocument();
    expect(screen.getByText("Agent runs")).toBeInTheDocument();
    expect(await screen.findByText("5 concurrent")).toBeInTheDocument();
    expect(screen.getByText("Active previews")).toBeInTheDocument();
    expect(await screen.findByText("7 per user")).toBeInTheDocument();
    expect(screen.getByText("Session max")).toBeInTheDocument();
    expect(screen.getByText("25 minutes")).toBeInTheDocument();
    expect(screen.getByText("Preview idle TTL")).toBeInTheDocument();
    expect(screen.getByText("5 hours")).toBeInTheDocument();
    expect(screen.getByText("Sandbox network")).toBeInTheDocument();
    expect(screen.getByText("Capacity")).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Show session lifecycle controls" }),
    ).toHaveTextContent("Sessions and cleanup");
    expect(screen.getByText("Sandbox defaults")).toBeInTheDocument();
    expect(screen.getByText("Advanced resource limits")).toBeInTheDocument();
    expect(screen.queryByText("Usage limits")).not.toBeInTheDocument();
    expect(screen.queryByText("Sessions")).not.toBeInTheDocument();
    expect(screen.queryByText("Cleanup defaults")).not.toBeInTheDocument();
    expect(screen.queryByText("Resource defaults")).not.toBeInTheDocument();
    expect(
      screen.queryByText(
        "These settings apply to sandbox runtimes across coding-agent sessions and previews.",
      ),
    ).not.toBeInTheDocument();
    expect(screen.queryByText("Runtime diagnostics")).not.toBeInTheDocument();
    // The Capacity card reads runtime status only for advisory fleet
    // capacity; there is no diagnostics section to render from it.
    expect(settingsRuntimeStatusMock).toHaveBeenCalled();

    await waitFor(() => {
      expect(screen.getByLabelText("Static egress IP")).toBeChecked();
    });
    expect(screen.getAllByText("203.0.113.10").length).toBeGreaterThan(0);
    expect(screen.getByLabelText("Concurrent agent runs")).toHaveValue(5);
    expect(screen.getByLabelText("Active previews per user")).toHaveValue(7);
    expect(screen.queryByLabelText("Maximum session length")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Agent tab tools")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Keep completed sessions for")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Idle preview timeout")).not.toBeInTheDocument();
    expect(
      screen.queryByLabelText("Keep sandbox while preview is active"),
    ).not.toBeInTheDocument();
    expect(
      screen.getByRole("combobox", { name: "Agent sandbox size" }),
    ).toHaveTextContent("Standard");
    expect(
      screen.getByRole("combobox", { name: "Preview sandbox size" }),
    ).toHaveTextContent("Small");
    expect(
      screen.getByLabelText("Allow repository resource requests"),
    ).not.toBeChecked();
    expect(
      screen.queryByLabelText("Preview CPU limit"),
    ).not.toBeInTheDocument();
    expect(
      screen.getByText("Large max · 1.5 cores · 4 GiB"),
    ).toBeInTheDocument();
  });

  it("defaults the maximum session length to one hour when unset", async () => {
    settingsGetMock.mockResolvedValueOnce({
      data: {
        id: "org-1",
        name: "Test Org",
        settings: {
          max_concurrent_runs: 5,
          preview_max_previews_per_user: 7,
        },
        created_at: "2026-05-01T12:00:00Z",
        updated_at: "2026-05-01T12:00:00Z",
      },
    });

    renderWithProviders(<RuntimeSettingsPage />);

    expect(await screen.findByText("1 hour")).toBeInTheDocument();

    await openSessionLifecycleControls();

    expect(screen.getByLabelText("Maximum session length")).toHaveValue(60);
  });

  it("uses concise visible helper copy with question mark tooltips for caveats", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    expect(
      await screen.findByRole("button", { name: "About static egress IP" }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "About concurrent agent runs" }),
    ).toBeInTheDocument();
    expect(
      screen.getByText(
        "Use one stable public IP for new and resumed sandboxes.",
      ),
    ).toBeInTheDocument();
    expect(
      screen.getByText(
        "Limit simultaneous coding-agent turns across the organization.",
      ),
    ).toBeInTheDocument();
    expect(
      screen.queryByText(
        "These settings apply to sandbox runtimes across coding-agent sessions and previews.",
      ),
    ).not.toBeInTheDocument();

    const user = userEvent.setup();
    await user.hover(
      screen.getByRole("button", { name: "About static egress IP" }),
    );
    expect(
      await screen.findAllByText(
        "Use this when external services need to allowlist sandbox traffic.",
      ),
    ).not.toHaveLength(0);
  });

  it("keeps session lifecycle controls collapsed until requested", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    expect(
      await screen.findByRole("button", {
        name: "Show session lifecycle controls",
      }),
    ).toBeInTheDocument();
    expect(screen.queryByLabelText("Maximum session length")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Agent tab tools")).not.toBeInTheDocument();

    await openSessionLifecycleControls();

    expect(
      screen.getByRole("button", { name: "Hide session lifecycle controls" }),
    ).toBeInTheDocument();
    expect(screen.getByLabelText("Maximum session length")).toHaveValue(25);
    expect(screen.getByLabelText("Agent tab tools")).not.toBeChecked();
    expect(screen.getByLabelText("Keep completed sessions for")).toHaveValue(
      120,
    );
    expect(screen.getByLabelText("Idle preview timeout")).toHaveValue(300);
    expect(
      screen.getByLabelText("Keep sandbox while preview is active"),
    ).not.toBeChecked();
  });

  it("allows the session lifecycle disclosure summary to wrap on narrow screens", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const disclosure = await screen.findByRole("button", {
      name: "Show session lifecycle controls",
    });
    const summary = await within(disclosure).findByText(/Session max 25 minutes/);
    const action = screen.getByTestId("session-lifecycle-disclosure-action");

    expect(disclosure).toHaveClass("items-start");
    expect(summary).toHaveClass("whitespace-normal");
    expect(action).toHaveClass("shrink-0");
  });

  it("keeps repository resource requests visible while exact resource caps stay advanced", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    await screen.findByLabelText("Allow repository resource requests");
    expect(
      screen.queryByLabelText("Preview disk limit"),
    ).not.toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(
      screen.getByRole("button", { name: "Show advanced resource limits" }),
    );

    const diskLimit = await screen.findByLabelText("Preview disk limit");
    const repositoryRequests = screen.getByLabelText(
      "Allow repository resource requests",
    );
    const sandboxDefaults = screen.getByTestId("sandbox-defaults-section");
    const advancedLimits = screen.getByTestId(
      "advanced-resource-limits-section",
    );

    expect(
      repositoryRequests.compareDocumentPosition(diskLimit) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(sandboxDefaults).toContainElement(repositoryRequests);
    expect(advancedLimits).toContainElement(diskLimit);
  });

  it("separates the advanced disclosure from the preceding row with a single rule", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const advancedLimits = await screen.findByTestId(
      "advanced-resource-limits-section",
    );
    const precedingRow = advancedLimits.previousElementSibling;
    const advancedCard = advancedLimits.querySelector('[data-slot="card"]');

    expect(precedingRow).toHaveClass("border-b");
    expect(advancedCard).not.toHaveClass("border-t");
  });

  it("shows one autosave indicator per save scope in the sandbox defaults card", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const sandboxDefaults = await screen.findByTestId(
      "sandbox-defaults-section",
    );

    expect(within(sandboxDefaults).getAllByRole("status")).toHaveLength(1);
  });

  it("keeps the lifecycle autosave indicator outside the disclosure trigger", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const disclosure = await screen.findByRole("button", {
      name: "Show session lifecycle controls",
    });

    expect(within(disclosure).queryByRole("status")).not.toBeInTheDocument();
    expect(disclosure).toHaveAttribute("aria-describedby");
  });

  it("left-aligns the public IP value with the setting copy", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const publicIPRow = await screen.findByTestId("public-ip-row");
    const publicIPValue = screen.getByTestId("public-ip-value");

    expect(publicIPRow).toContainElement(publicIPValue);
    expect(publicIPValue).toHaveClass("self-start");
  });

  it("renders stepped number fields as one attached control", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const stepper = await screen.findByRole("group", {
      name: "Concurrent agent runs controls",
    });

    expect(stepper).toHaveClass("rounded-md");
    expect(stepper).toContainElement(
      screen.getByRole("button", { name: "Decrease Concurrent agent runs" }),
    );
    expect(stepper).toContainElement(
      screen.getByLabelText("Concurrent agent runs"),
    );
    expect(stepper).toContainElement(
      screen.getByRole("button", { name: "Increase Concurrent agent runs" }),
    );
  });

  it("uses a section disclosure for advanced resource settings", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const user = userEvent.setup();
    const disclosure = await screen.findByRole("button", {
      name: "Show advanced resource limits",
    });

    expect(disclosure).toHaveTextContent("Advanced resource limits");
    expect(disclosure).toHaveTextContent("Show");
    await waitFor(() => {
      expect(disclosure).toHaveTextContent("Large max · 1.5 cores · 4 GiB");
    });

    await user.click(disclosure);

    expect(
      screen.getByRole("button", { name: "Hide advanced resource limits" }),
    ).toBeInTheDocument();
    expect(
      await screen.findByLabelText("Preview disk limit"),
    ).toBeInTheDocument();
  });

  it("saves runtime settings through the existing org settings API", async () => {
    settingsUpdateMock
      .mockResolvedValueOnce({
        data: {
          id: "org-1",
          name: "Test Org",
          settings: {
            max_concurrent_runs: 5,
            max_session_duration_seconds: 1500,
            preview_max_previews_per_user: 7,
            coding_agent_tab_tools_enabled: false,
            sandbox_network: { static_egress_enabled: false },
          },
          created_at: "2026-05-01T12:00:00Z",
          updated_at: "2026-05-06T15:30:00Z",
        },
      })
      .mockResolvedValueOnce({
        data: {
          id: "org-1",
          name: "Test Org",
          settings: {
            max_concurrent_runs: 5,
            max_session_duration_seconds: 1500,
            preview_max_previews_per_user: 7,
            coding_agent_tab_tools_enabled: true,
            sandbox_network: { static_egress_enabled: false },
          },
          created_at: "2026-05-01T12:00:00Z",
          updated_at: "2026-05-06T15:30:00Z",
        },
      });
    renderWithProviders(<RuntimeSettingsPage />);

    const user = userEvent.setup();
    await user.click(await screen.findByLabelText("Static egress IP"));
    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { sandbox_network: { static_egress_enabled: false } },
      });
    });

    await openSessionLifecycleControls(user);
    await user.click(screen.getByLabelText("Agent tab tools"));
    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { coding_agent_tab_tools_enabled: true },
      });
    });
  });

  it("saves numeric runtime limits using the same clamped settings fields", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const user = userEvent.setup();
    const concurrentRuns = await screen.findByLabelText(
      "Concurrent agent runs",
    );
    await user.click(concurrentRuns);
    await user.keyboard("{Control>}a{/Control}8");
    await user.tab();

    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { max_concurrent_runs: 8 },
      });
    });

    await openSessionLifecycleControls(user);
    const sessionDuration = screen.getByLabelText("Maximum session length");
    await user.click(sessionDuration);
    await user.keyboard("{Control>}a{/Control}30");
    await user.tab();

    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { max_session_duration_seconds: 1800 },
      });
    });

    const previewLimit = screen.getByLabelText("Active previews per user");
    await user.click(previewLimit);
    await user.keyboard("{Control>}a{/Control}99");
    await user.tab();

    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { preview_max_previews_per_user: 20 },
      });
    });
  });

  it("uses the current setting value when stepping an empty numeric field", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const user = userEvent.setup();
    const concurrentRuns = await screen.findByLabelText(
      "Concurrent agent runs",
    );
    await user.clear(concurrentRuns);
    await user.click(
      screen.getByRole("button", { name: "Increase Concurrent agent runs" }),
    );

    await waitFor(() => {
      expect(concurrentRuns).toHaveValue(6);
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { max_concurrent_runs: 6 },
      });
    });
  });

  it("saves preview CPU limits as millicores while showing cores", async () => {
    renderWithProviders(<RuntimeSettingsPage />);

    const user = userEvent.setup();
    await user.click(
      await screen.findByRole("button", {
        name: "Show advanced resource limits",
      }),
    );
    const cpuLimit = await screen.findByLabelText("Preview CPU limit");
    await waitFor(() => {
      expect(cpuLimit).toHaveValue(1.5);
    });

    await user.click(cpuLimit);
    await user.keyboard("{Control>}a{/Control}2.25");
    await user.tab();

    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { sandbox_resources: { preview_max_cpu_millis: 2000 } },
      });
    });
    expect(cpuLimit).toHaveValue(2);
  });

  it("does not round and save an unchanged preview CPU value on blur", async () => {
    settingsGetMock.mockResolvedValue({
      data: {
        id: "org-1",
        name: "Test Org",
        settings: {
          sandbox_resources: {
            preview_max_cpu_millis: 333,
          },
        },
        created_at: "2026-05-01T12:00:00Z",
        updated_at: "2026-05-01T12:00:00Z",
      },
    });
    renderWithProviders(<RuntimeSettingsPage />);

    const user = userEvent.setup();
    await user.click(
      await screen.findByRole("button", {
        name: "Show advanced resource limits",
      }),
    );
    const cpuLimit = await screen.findByLabelText("Preview CPU limit");
    await waitFor(() => {
      expect(cpuLimit).toHaveValue(0.33);
    });
    settingsUpdateMock.mockClear();

    await user.click(cpuLimit);
    await user.tab();

    expect(settingsUpdateMock).not.toHaveBeenCalled();
    expect(cpuLimit).toHaveValue(0.33);
  });

  it("saves lifecycle defaults", async () => {
    settingsUpdateMock
      .mockResolvedValueOnce({
        data: {
          id: "org-1",
          name: "Test Org",
          settings: {
            sandbox_lifecycle: {
              completed_session_retention_minutes: 90,
              idle_preview_ttl_minutes: 300,
              preview_holds_sandbox: false,
            },
          },
          created_at: "2026-05-01T12:00:00Z",
          updated_at: "2026-05-06T15:30:00Z",
        },
      })
      .mockResolvedValueOnce({
        data: {
          id: "org-1",
          name: "Test Org",
          settings: {
            sandbox_lifecycle: {
              completed_session_retention_minutes: 90,
              idle_preview_ttl_minutes: 300,
              preview_holds_sandbox: true,
            },
          },
          created_at: "2026-05-01T12:00:00Z",
          updated_at: "2026-05-06T15:30:00Z",
        },
      });
    renderWithProviders(<RuntimeSettingsPage />);

    const user = await openSessionLifecycleControls();
    const retention = await screen.findByLabelText(
      "Keep completed sessions for",
    );
    await user.click(retention);
    await user.keyboard("{Control>}a{/Control}90");
    await user.tab();

    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: {
          sandbox_lifecycle: { completed_session_retention_minutes: 90 },
        },
      });
    });

    await user.click(
      screen.getByLabelText("Keep sandbox while preview is active"),
    );
    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { sandbox_lifecycle: { preview_holds_sandbox: true } },
      });
    });
  });

  it("saves resource defaults", async () => {
    settingsUpdateMock
      .mockResolvedValueOnce({
        data: {
          id: "org-1",
          name: "Test Org",
          settings: {
            sandbox_resources: {
              agent_default_tier: "large",
              preview_default_tier: "small",
              allow_repo_resource_requests: false,
              preview_max_tier: "large",
              preview_max_cpu_millis: 1500,
              preview_max_memory_mib: 4096,
              preview_max_ephemeral_disk_mib: 6144,
            },
          },
          created_at: "2026-05-01T12:00:00Z",
          updated_at: "2026-05-06T15:30:00Z",
        },
      })
      .mockResolvedValueOnce({
        data: {
          id: "org-1",
          name: "Test Org",
          settings: {
            sandbox_resources: {
              agent_default_tier: "large",
              preview_default_tier: "small",
              allow_repo_resource_requests: true,
              preview_max_tier: "large",
              preview_max_cpu_millis: 1500,
              preview_max_memory_mib: 4096,
              preview_max_ephemeral_disk_mib: 6144,
            },
          },
          created_at: "2026-05-01T12:00:00Z",
          updated_at: "2026-05-06T15:30:00Z",
        },
      });
    renderWithProviders(<RuntimeSettingsPage />);

    const user = userEvent.setup();
    await user.click(
      await screen.findByRole("combobox", { name: "Agent sandbox size" }),
    );
    await user.click(await screen.findByRole("option", { name: "Large" }));

    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { sandbox_resources: { agent_default_tier: "large" } },
      });
    });

    await user.click(
      screen.getByLabelText("Allow repository resource requests"),
    );
    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { sandbox_resources: { allow_repo_resource_requests: true } },
      });
    });

    await user.click(
      screen.getByRole("button", { name: "Show advanced resource limits" }),
    );
    const memoryMax = screen.getByLabelText("Preview memory limit");
    await user.click(memoryMax);
    await user.keyboard("{Control>}a{/Control}99999");
    await user.tab();

    await waitFor(() => {
      expect(settingsUpdateMock).toHaveBeenCalledWith({
        settings: { sandbox_resources: { preview_max_memory_mib: 8192 } },
      });
    });
  });

  it("does not show unavailability message when static egress is intentionally disabled", async () => {
    settingsGetMock.mockResolvedValue({
      data: {
        id: "org-1",
        name: "Test Org",
        settings: { sandbox_network: { static_egress_enabled: false } },
        created_at: "2026-05-01T12:00:00Z",
        updated_at: "2026-05-01T12:00:00Z",
      },
    });
    settingsNetworkStatusMock.mockResolvedValue({
      data: {
        static_egress_available: false,
        static_egress_enabled: false,
        static_egress_public_ip: "203.0.113.10",
      },
    });

    renderWithProviders(<RuntimeSettingsPage />);

    await waitFor(() => {
      expect(screen.getByLabelText("Static egress IP")).not.toBeChecked();
    });
    expect(
      screen.queryByText(
        "Static egress is not currently available for new sandbox starts.",
      ),
    ).not.toBeInTheDocument();
  });

  it("does not show backend worker capability diagnostics", async () => {
    settingsNetworkStatusMock.mockResolvedValue({
      data: {
        static_egress_available: false,
        static_egress_enabled: true,
        static_egress_public_ip: "203.0.113.10",
        static_egress_unavailable_reason: "worker capability mismatch",
      },
    });

    renderWithProviders(<RuntimeSettingsPage />);

    expect(
      await screen.findByText(
        "Static egress is not currently available for new sandbox starts.",
      ),
    ).toBeInTheDocument();
    expect(
      screen.queryByText("worker capability mismatch"),
    ).not.toBeInTheDocument();
  });
});

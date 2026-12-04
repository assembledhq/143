import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { http, HttpResponse } from "msw";
import { createTestQueryClient, fireEvent, renderWithProviders, screen, userEvent, waitFor, within } from "@/test/test-utils";
import { notify } from "@/lib/notify";
import { server } from "@/test/mocks/server";
import type { CodingCredentialSummary } from "@/lib/types";
import { act } from "@testing-library/react";
import { getActiveOrgId, setActiveOrgId } from "@/lib/active-org";
import AgentPage from "./page";
import { reorderRows } from "./credential-row-order";

const mockUseAuth = vi.fn(() => ({
  user: { id: "user-1", org_id: "org-1", role: "admin", email: "admin@example.com", name: "Admin", created_at: "", role_display: "admin" },
}));

vi.mock("@/hooks/use-auth", () => ({
  useAuth: () => mockUseAuth(),
}));

function installHandlers() {
  server.use(
    http.get("/api/v1/coding-credentials", ({ request }) => {
      const scope = new URL(request.url).searchParams.get("scope");
      if (scope !== "org") {
        return HttpResponse.json({ data: [], meta: { scope } });
      }
      return HttpResponse.json({
        data: [
          {
            id: "auth-1",
            org_id: "org-1",
            priority: 1,
            agent: "codex",
            auth_type: "subscription",
            label: "Team seat A",
            scope: "org",
            provider: "openai_subscription",
            status: "healthy",
            is_default: true,
            usage_note: "ChatGPT Plus",
            created_at: "2026-04-22T10:00:00Z",
            updated_at: "2026-04-22T10:00:00Z",
          },
        ],
        meta: {},
      });
    }),
    http.get("/api/v1/settings", () =>
      HttpResponse.json({
        data: {
          id: "org-1",
          name: "Acme",
          settings: {
            default_agent_type: "codex",
            coding_agent_model_defaults: {
              codex: "gpt-5.6-sol",
              claude_code: "claude-opus-5",
            },
            coding_agent_reasoning_defaults: {
              codex: "high",
              claude_code: "max",
            },
            max_concurrent_runs: 5,
            max_session_duration_seconds: 1500,
            agent_config: {},
          },
          created_at: "2026-04-22T10:00:00Z",
          updated_at: "2026-04-22T10:00:00Z",
        },
      }),
    ),
  );
}

describe("Agent settings page", () => {
  let previousOrg: string | null;
  beforeEach(() => {
    previousOrg = getActiveOrgId();
    setActiveOrgId("org-1");
  });
  afterEach(() => act(() => setActiveOrgId(previousOrg)));

  it("waits for the workspace before editing coding defaults", async () => {
    setActiveOrgId(null);
    installHandlers();
    renderWithProviders(<AgentPage />);
    const model = screen.getByLabelText("Organization default Codex model");
    expect(model).toBeDisabled();
    expect(screen.getByLabelText("Organization default Claude Code reasoning")).toBeDisabled();
    expect(screen.getByRole("button", { name: "Add auth" })).toBeEnabled();
    act(() => setActiveOrgId("org-1"));
    await waitFor(() => expect(model).toBeEnabled());
    expect(model).toHaveTextContent("gpt-5.6-sol");
  });

  it("explains how to finish Make default when the workspace changes during credential creation", async () => {
    installHandlers();
    const createdScopes: (string | null)[] = [];
    const promotions: string[] = [];
    const warning = vi.spyOn(notify, "warning");
    let release!: () => void;
    const pending = new Promise<void>((resolve) => { release = resolve; });
    server.use(
      http.post("/api/v1/coding-credentials", async ({ request }) => {
        createdScopes.push(request.headers.get("X-Active-Org-ID"));
        await pending;
        return HttpResponse.json({ id: "new-seat", org_id: "org-1", agent: "codex", priority: 2, status: "healthy" });
      }),
      http.patch("/api/v1/coding-credentials/reorder", () => { promotions.push("reorder"); return HttpResponse.json({}); }),
      http.patch("/api/v1/settings", () => { promotions.push("settings"); return HttpResponse.json({}); }),
    );
    const user = userEvent.setup();
    try {
      renderWithProviders(<AgentPage />);
      await user.click(screen.getByRole("button", { name: "Add auth" }));
      const dialog = await screen.findByRole("dialog");
      await user.click(within(dialog).getByRole("radio", { name: /API key/ }));
      fireEvent.change(within(dialog).getByPlaceholderText("sk-..."), { target: { value: "synthetic-test-key" } });
      await user.click(within(dialog).getByRole("combobox", { name: "Insertion point" }));
      await user.click(screen.getByRole("option", { name: "Make default" }));
      await user.click(within(dialog).getByRole("button", { name: "Save auth" }));
      await waitFor(() => expect(createdScopes).toEqual(["org-1"]));
      act(() => setActiveOrgId("org-2"));
      release();
      await waitFor(() => expect(warning).toHaveBeenCalledWith("Credential added", { description: expect.stringContaining("Set as default") }));
      expect(promotions).toEqual([]);
    } finally {
      release();
    }
  });

  it("reports and repairs an interrupted credential promotion in the original workspace", async () => {
    const partial = vi.spyOn(notify, "warning");
    installHandlers();
    const queryClient = createTestQueryClient();
    let finishReorder!: () => void;
    const reorderResponse = new Promise<void>((resolve) => { finishReorder = resolve; });
    const reorderScopes: (string | null)[] = [];
    const settingsWrites: { org: string | null; body: unknown }[] = [];
    let order = ["a", "b"];
    let defaultAgent = "codex";
    server.use(
      http.get("/api/v1/settings", ({ request }) => HttpResponse.json({ data: {
        id: request.headers.get("X-Active-Org-ID"), settings: { default_agent_type: defaultAgent },
      } })),
      http.get("/api/v1/coding-credentials", () => HttpResponse.json({ data: order.map((id, i) => ({
        id, org_id: "org-1", priority: i + 1, agent: id === "a" ? "codex" : "claude_code",
        label: id === "a" ? "Seat A" : "Seat B", status: "healthy", auth_type: "subscription",
      })), meta: {} })),
      http.patch("/api/v1/coding-credentials/reorder", async ({ request }) => {
        reorderScopes.push(request.headers.get("X-Active-Org-ID"));
        const body = await request.json() as { ordered_ids: string[] };
        order = body.ordered_ids;
        await reorderResponse;
        return HttpResponse.json({});
      }),
      http.patch("/api/v1/settings", async ({ request }) => {
        const body = await request.json() as { settings: { default_agent_type: string } };
        settingsWrites.push({ org: request.headers.get("X-Active-Org-ID"), body });
        defaultAgent = body.settings.default_agent_type;
        return HttpResponse.json({ data: { id: request.headers.get("X-Active-Org-ID"), settings: body.settings } });
      }),
    );
    const first = renderWithProviders(<AgentPage />, { queryClient });
    const [move] = await screen.findAllByRole("button", { name: "Move Seat B up" });
    await waitFor(() => expect(move).toBeEnabled());
    await userEvent.click(move);
    await waitFor(() => expect(reorderScopes).toEqual(["org-1"]));
    act(() => setActiveOrgId("org-2"));
    first.unmount();
    finishReorder();
    await waitFor(() => expect(queryClient.isMutating()).toBe(0));
    expect(settingsWrites).toEqual([]);
    expect(order).toEqual(["b", "a"]);
    expect(partial).toHaveBeenCalledWith(expect.stringMatching(/order saved/i), expect.anything());

    act(() => setActiveOrgId("org-1"));
    renderWithProviders(<AgentPage />);
    await userEvent.click((await screen.findAllByRole("button", { name: "Edit Seat B" }))[0]);
    const retry = screen.getByRole("button", { name: "Set as default" });
    await waitFor(() => expect(retry).toBeEnabled());
    await userEvent.click(retry);
    await waitFor(() => expect(settingsWrites).toEqual([{
      org: "org-1", body: { settings: { default_agent_type: "claude_code" } },
    }]));
    await waitFor(() => expect(retry).toBeDisabled());
    expect(reorderScopes).toEqual(["org-1"]);
  });

  it("renders the stack helper text without shared runtime controls", async () => {
    installHandlers();

    renderWithProviders(<AgentPage />);

    expect(screen.getByText("Coding agents")).toBeInTheDocument();
    expect((await screen.findAllByText("Team seat A")).length).toBeGreaterThan(0);
    expect(screen.getByRole("heading", { name: "Organization-wide auths" })).toBeInTheDocument();
    expect(screen.getByText("Personal auths run first for each user. When none are available, sessions fall back to this stack, running top to bottom. Move the auth you want to prefer higher in the list.")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "View personal auths" })).toHaveAttribute("href", "/settings/account");
    expect(screen.queryByRole("link", { name: "Sandboxes" })).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Max concurrent sessions")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Session max time (minutes)")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Agent tab tools")).not.toBeInTheDocument();
    expect(screen.getByText("Organization defaults")).toBeInTheDocument();
    expect(screen.getByLabelText("Organization default Codex model")).toHaveTextContent("gpt-5.6-sol");
    expect(screen.getByLabelText("Organization default Claude Code model")).toHaveTextContent("claude-opus-5");
    expect(screen.getByLabelText("Organization default Codex reasoning")).toHaveTextContent("High");
    expect(screen.getByLabelText("Organization default Claude Code reasoning")).toHaveTextContent("Max");
  });

  it("shows the platform defaults for an org that never saved coding-agent defaults", async () => {
    // GET /settings returns the raw settings blob, but ParseOrgSettings back-fills
    // these server-side — so an absent key still runs sessions on gpt-5.6-sol/high
    // and the UI has to say so instead of "Provider default". The explicit
    // Claude Code reasoning below is the marker that the response has landed.
    installHandlers();
    server.use(
      http.get("/api/v1/settings", () =>
        HttpResponse.json({
          data: {
            id: "org-1",
            name: "Acme",
            settings: {
              default_agent_type: "codex",
              coding_agent_reasoning_defaults: { claude_code: "low" },
              agent_config: {},
            },
            created_at: "2026-04-22T10:00:00Z",
            updated_at: "2026-04-22T10:00:00Z",
          },
        }),
      ),
    );

    renderWithProviders(<AgentPage />);

    await waitFor(() => {
      expect(screen.getByLabelText("Organization default Claude Code reasoning")).toHaveTextContent("Low");
    });
    expect(screen.getByLabelText("Organization default Codex model")).toHaveTextContent("gpt-5.6-sol");
    expect(screen.getByLabelText("Organization default Claude Code model")).toHaveTextContent("claude-opus-5");
    expect(screen.getByLabelText("Organization default Codex reasoning")).toHaveTextContent("High");
  });

  it("shows an explicitly stored opt-out instead of the platform default", async () => {
    installHandlers();
    server.use(
      http.get("/api/v1/settings", () =>
        HttpResponse.json({
          data: {
            id: "org-1",
            name: "Acme",
            settings: {
              default_agent_type: "codex",
              coding_agent_model_defaults: { codex: "" },
              coding_agent_reasoning_defaults: { codex: "" },
              agent_config: {},
            },
            created_at: "2026-04-22T10:00:00Z",
            updated_at: "2026-04-22T10:00:00Z",
          },
        }),
      ),
    );

    renderWithProviders(<AgentPage />);

    await waitFor(() => {
      expect(screen.getByLabelText("Organization default Codex model")).toHaveTextContent("Provider default");
    });
    expect(screen.getByLabelText("Organization default Codex reasoning")).toHaveTextContent("Agent default");
  });

  it("surfaces a stored model that is no longer offered", async () => {
    // Radix renders an unmatched value as the placeholder, which would read as
    // "nothing is set" for a setting that is stored but inert.
    installHandlers();
    server.use(
      http.get("/api/v1/settings", () =>
        HttpResponse.json({
          data: {
            id: "org-1",
            name: "Acme",
            settings: {
              default_agent_type: "codex",
              coding_agent_model_defaults: { codex: "gpt-4-retired" },
              agent_config: {},
            },
            created_at: "2026-04-22T10:00:00Z",
            updated_at: "2026-04-22T10:00:00Z",
          },
        }),
      ),
    );

    renderWithProviders(<AgentPage />);

    await waitFor(() => {
      expect(screen.getByLabelText("Organization default Codex model")).toHaveTextContent("gpt-4-retired (no longer available)");
    });
  });

  it("patches only the edited coding-agent default", async () => {
    // The server deep-merges settings, so sending the untouched agent back would
    // let a second edit revert the first one it raced with off a stale cache.
    const user = userEvent.setup();
    let capturedBody: Record<string, unknown> | null = null;

    installHandlers();
    server.use(
      http.patch("/api/v1/settings", async ({ request }) => {
        capturedBody = await request.json() as Record<string, unknown>;
        return HttpResponse.json({
          data: {
            id: "org-1",
            name: "Acme",
            settings: { default_agent_type: "codex", agent_config: {} },
            created_at: "2026-04-22T10:00:00Z",
            updated_at: "2026-04-22T10:00:00Z",
          },
        });
      }),
    );

    renderWithProviders(<AgentPage />);

    await user.click(await screen.findByLabelText("Organization default Codex reasoning"));
    await user.click(await screen.findByRole("option", { name: "Extra High" }));

    await waitFor(() => {
      expect(capturedBody).not.toBeNull();
    });
    expect(capturedBody).toEqual({
      settings: { coding_agent_reasoning_defaults: { codex: "xhigh" } },
    });
  });

  it("serializes coding-agent default updates", async () => {
    const user = userEvent.setup();
    let resolveUpdate: (() => void) | undefined;

    installHandlers();
    server.use(
      http.patch("/api/v1/settings", async () => {
        await new Promise<void>((resolve) => {
          resolveUpdate = resolve;
        });
        return HttpResponse.json({
          data: {
            id: "org-1",
            name: "Acme",
            settings: { default_agent_type: "codex", agent_config: {} },
            created_at: "2026-04-22T10:00:00Z",
            updated_at: "2026-04-22T10:00:00Z",
          },
        });
      }),
    );

    renderWithProviders(<AgentPage />);

    await user.click(await screen.findByLabelText("Organization default Codex reasoning"));
    await user.click(await screen.findByRole("option", { name: "Extra High" }));

    await waitFor(() => {
      expect(resolveUpdate).toBeDefined();
      expect(screen.getByLabelText("Organization default Codex model")).toBeDisabled();
      expect(screen.getByLabelText("Organization default Claude Code model")).toBeDisabled();
      expect(screen.getByLabelText("Organization default Codex reasoning")).toBeDisabled();
      expect(screen.getByLabelText("Organization default Claude Code reasoning")).toBeDisabled();
    });

    resolveUpdate?.();
    await waitFor(() => {
      expect(screen.getByLabelText("Organization default Codex model")).toBeEnabled();
    });
  });

  it("aligns the personal auths link with the organization auths description", async () => {
    installHandlers();

    renderWithProviders(<AgentPage />);

    const description = screen.getByText(
      "Personal auths run first for each user. When none are available, sessions fall back to this stack, running top to bottom. Move the auth you want to prefer higher in the list.",
    );
    const descriptionRow = description.closest("[data-testid='org-auths-description-row']");

    expect(descriptionRow, "description should be wrapped in an action row").not.toBeNull();
    expect(within(descriptionRow as HTMLElement).getByRole("link", { name: "View personal auths" })).toHaveAttribute(
      "href",
      "/settings/account",
    );
  });

  it("shows auth resolution notice in read-only view for non-admin users", async () => {
    mockUseAuth.mockReturnValueOnce({
      user: { id: "user-2", org_id: "org-1", role: "member", email: "member@example.com", name: "Member", created_at: "", role_display: "member" },
    });
    installHandlers();

    renderWithProviders(<AgentPage />);

    expect(await screen.findByText("Read-only view. Only admins can add, edit, or reorder coding auths.")).toBeInTheDocument();
    expect(screen.getByText("Personal auths run first for each user. When none are available, sessions fall back to this stack, running top to bottom.")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "View personal auths" })).toHaveAttribute("href", "/settings/account");
    expect(screen.queryByRole("link", { name: "Sandboxes" })).not.toBeInTheDocument();
  });

  it("keeps the details sheet closed after dismissing it", async () => {
    const user = userEvent.setup();
    installHandlers();

    renderWithProviders(<AgentPage />);

    await user.click((await screen.findAllByRole("button", { name: "Team seat A" }))[0]);
    expect(screen.getByText("Usage note")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Close" }));

    await waitFor(() => {
      expect(screen.queryByText("Usage note")).not.toBeInTheDocument();
    });
  });

  it("capitalizes status and usage note in the details sheet", async () => {
    const user = userEvent.setup();
    installHandlers();
    server.use(
      http.get("/api/v1/coding-credentials", ({ request }) => {
        const scope = new URL(request.url).searchParams.get("scope");
        if (scope !== "org") {
          return HttpResponse.json({ data: [], meta: { scope } });
        }
        return HttpResponse.json({
          data: [
            {
              id: "auth-1",
              org_id: "org-1",
              priority: 1,
              agent: "codex",
              auth_type: "subscription",
              label: "Team seat A",
              scope: "org",
              provider: "openai_subscription",
              status: "needs_reauth",
              is_default: true,
              usage_note: "chatgpt plus",
              created_at: "2026-04-22T10:00:00Z",
              updated_at: "2026-04-22T10:00:00Z",
            },
          ],
          meta: {},
        });
      }),
    );

    renderWithProviders(<AgentPage />);

    await user.click((await screen.findAllByRole("button", { name: "Team seat A" }))[0]);

    expect(screen.getByText("Needs Reauth")).toBeInTheDocument();
    expect(screen.getByText("Chatgpt Plus")).toBeInTheDocument();
  });

  it("shows expanded provider choices in the add auth modal", async () => {
    const user = userEvent.setup();
    installHandlers();

    renderWithProviders(<AgentPage />);

    await user.click(screen.getByRole("button", { name: "Add auth" }));

    expect(await screen.findByText("OpenCode")).toBeInTheDocument();
    expect(screen.getAllByText("Amp").length).toBeGreaterThan(0);
    expect(screen.getAllByText("Pi").length).toBeGreaterThan(0);
    expect(screen.queryByText(/Leave blank and we'll generate a sensible name/)).not.toBeInTheDocument();
    expect(screen.queryByText(/OpenAI Codex with ChatGPT subscription/)).not.toBeInTheDocument();
    expect(screen.getByPlaceholderText("Optional — defaults to “Codex subscription”")).toBeInTheDocument();
  });

  it("hides auth type selection for API-key-only providers and shows Amp/Pi defaults", async () => {
    const user = userEvent.setup();
    installHandlers();

    renderWithProviders(<AgentPage />);

    await user.click(screen.getByRole("button", { name: "Add auth" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(screen.getByLabelText("OpenCode"));

    expect(within(dialog).queryByText("Auth type")).not.toBeInTheDocument();

    await user.click(screen.getByLabelText("Amp"));

    expect(within(dialog).queryByText("Auth type")).not.toBeInTheDocument();
    await user.click(screen.getByRole("combobox", { name: "Default mode" }));
    expect(await screen.findByRole("option", { name: "Smart" })).toBeInTheDocument();
    expect(screen.getByRole("option", { name: "Deep" })).toBeInTheDocument();
    expect(screen.getByRole("option", { name: "Large" })).toBeInTheDocument();
    expect(screen.getByRole("option", { name: "Rush" })).toBeInTheDocument();
    await user.keyboard("{Escape}");

	    await user.click(screen.getByLabelText("Pi"));
	    expect(within(dialog).queryByText("Auth type")).not.toBeInTheDocument();
	    expect(within(dialog).getByLabelText("Default model")).toBeInTheDocument();
	    expect(within(dialog).getByPlaceholderText("pi_...")).toBeInTheDocument();
	    expect(within(dialog).getByRole("button", { name: "Save auth" })).toBeDisabled();

	    await user.click(screen.getByLabelText("OpenCode"));
	    expect(within(dialog).queryByText("Auth type")).not.toBeInTheDocument();
	    expect(within(dialog).getByLabelText("OpenCode provider")).toBeInTheDocument();
	    expect(within(dialog).getByLabelText("Default model")).toBeInTheDocument();
	    expect(within(dialog).getByText("Note: we recommend using OpenRouter routes, which are pinned to US based inference providers. Native OpenCode routes are not provider-pinned.")).toBeInTheDocument();
	    expect(within(dialog).queryByLabelText("Custom model override")).not.toBeInTheDocument();
	    expect(within(dialog).getByRole("button", { name: "Advanced OpenCode model" })).toBeInTheDocument();
	    expect(within(dialog).getByPlaceholderText("OpenCode or provider key")).toBeInTheDocument();
	  });

	  it("creates OpenCode auth with a detected backing provider and custom model override", async () => {
	    const user = userEvent.setup();
	    let capturedBody: Record<string, unknown> | null = null;

	    installHandlers();
	    server.use(
	      http.post("/api/v1/coding-credentials", async ({ request }) => {
	        capturedBody = await request.json() as Record<string, unknown>;
	        return HttpResponse.json({
	          id: "auth-opencode",
	          org_id: "org-1",
	          priority: 2,
	          agent: "opencode",
	          auth_type: "api_key",
	          label: "OpenCode API key",
	          scope: "org",
	          provider: "opencode",
	          status: "healthy",
	          is_default: false,
	          created_at: "2026-04-22T10:00:00Z",
	          updated_at: "2026-04-22T10:00:00Z",
	        });
	      }),
	    );

	    renderWithProviders(<AgentPage />);

	    await user.click(screen.getByRole("button", { name: "Add auth" }));
	    const dialog = await screen.findByRole("dialog");
	    await user.click(screen.getByLabelText("OpenCode"));
	    expect(within(dialog).getByRole("combobox", { name: "Default model" })).toHaveTextContent("openrouter/z-ai/glm-5.2");
	    fireEvent.change(within(dialog).getByPlaceholderText("OpenCode or provider key"), {
	      target: { value: "sk-or-opencode" },
	    });
	    expect(await within(dialog).findByText("Detected OpenRouter key from the sk-or prefix.")).toBeInTheDocument();
	    expect(within(dialog).queryByLabelText("Custom model override")).not.toBeInTheDocument();
	    await user.click(within(dialog).getByRole("button", { name: "Advanced OpenCode model" }));
	    expect(within(dialog).getByRole("button", { name: "What custom OpenCode model override does" })).toBeInTheDocument();
	    fireEvent.change(within(dialog).getByLabelText("Custom model override"), {
	      target: { value: "xai/grok-code-fast" },
	    });
	    await user.click(within(dialog).getByRole("button", { name: "Save auth" }));

	    await waitFor(() => {
	      expect(capturedBody).toMatchObject({
	        agent: "opencode",
	        auth_type: "api_key",
	        label: "OpenCode via OpenRouter key",
	        api_key: "sk-or-opencode",
	        api_type: "openrouter",
	        agent_defaults: {
	          OPENCODE_MODEL: "openrouter/z-ai/glm-5.2",
	          OPENCODE_MODEL_CUSTOM: "xai/grok-code-fast",
	        },
	      });
	    });
	  }, 20000);

	  it("detects an OpenRouter OpenCode key and saves the detected preset", async () => {
	    const user = userEvent.setup();
	    let capturedBody: Record<string, unknown> | null = null;

	    installHandlers();
	    server.use(
	      http.post("/api/v1/coding-credentials", async ({ request }) => {
	        capturedBody = await request.json() as Record<string, unknown>;
	        return HttpResponse.json({
	          id: "auth-opencode",
	          org_id: "org-1",
	          priority: 2,
	          agent: "opencode",
	          auth_type: "api_key",
	          label: "OpenCode via OpenRouter key",
	          scope: "org",
	          provider: "opencode",
	          status: "healthy",
	          is_default: false,
	          created_at: "2026-04-22T10:00:00Z",
	          updated_at: "2026-04-22T10:00:00Z",
	        });
	      }),
	    );

	    renderWithProviders(<AgentPage />);

	    await user.click(screen.getByRole("button", { name: "Add auth" }));
	    const dialog = await screen.findByRole("dialog");
	    await user.click(screen.getByLabelText("OpenCode"));
	    fireEvent.change(within(dialog).getByPlaceholderText("OpenCode or provider key"), {
	      target: { value: "sk-or-v1-opencode" },
	    });

	    expect(await within(dialog).findByText("Detected OpenRouter key from the sk-or prefix.")).toBeInTheDocument();

	    await user.click(within(dialog).getByRole("button", { name: "Save auth" }));

	    await waitFor(() => {
	      expect(capturedBody).toMatchObject({
	        label: "OpenCode via OpenRouter key",
	        api_key: "sk-or-v1-opencode",
	        api_type: "openrouter",
	        agent_defaults: {
	          OPENCODE_MODEL: "openrouter/z-ai/glm-5.2",
	        },
	      });
	    });
	  }, 20000);

	  it("creates Amp auth and defaults in a single coding-auth request", async () => {
    const user = userEvent.setup();
    let capturedBody: Record<string, unknown> | null = null;
    let settingsPatched = false;

    installHandlers();
    server.use(
      // The unified create endpoint returns the new row unwrapped.
      http.post("/api/v1/coding-credentials", async ({ request }) => {
        capturedBody = await request.json() as Record<string, unknown>;
        return HttpResponse.json({
          id: "auth-2",
          org_id: "org-1",
          priority: 2,
          agent: "amp",
          auth_type: "api_key",
          label: "Amp API key",
          scope: "org",
          provider: "amp",
          status: "healthy",
          is_default: false,
          created_at: "2026-04-22T10:00:00Z",
          updated_at: "2026-04-22T10:00:00Z",
        });
      }),
      http.patch("/api/v1/settings", () => {
        settingsPatched = true;
        return HttpResponse.json({
          data: {
            id: "org-1",
            name: "Acme",
            settings: {
              default_agent_type: "codex",
              max_concurrent_runs: 5,
              max_session_duration_seconds: 1500,
              agent_config: {},
            },
            created_at: "2026-04-22T10:00:00Z",
            updated_at: "2026-04-22T10:00:00Z",
          },
        });
      }),
    );

    renderWithProviders(<AgentPage />);

    await user.click(screen.getByRole("button", { name: "Add auth" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(screen.getByLabelText("Amp"));
    await user.type(within(dialog).getByPlaceholderText("amp_..."), "amp_123");
    await user.click(within(dialog).getByRole("combobox", { name: "Default mode" }));
    await user.click(await screen.findByRole("option", { name: "Deep" }));
    await user.click(within(dialog).getByRole("button", { name: "Save auth" }));

    await waitFor(() => {
      expect(capturedBody).not.toBeNull();
    });
    expect(capturedBody).toMatchObject({
      scope: "org",
      agent: "amp",
      auth_type: "api_key",
      api_key: "amp_123",
      agent_defaults: {
        AMP_MODE: "deep",
      },
    });
    expect(settingsPatched).toBe(false);
  });

  it("uses concise auth type helper text", async () => {
    const user = userEvent.setup();
    installHandlers();

    renderWithProviders(<AgentPage />);

    await user.click(screen.getByRole("button", { name: "Add auth" }));

    expect(await screen.findByText("Use this when a seat is already provisioned and you want managed sign-in.")).toBeInTheDocument();
    expect(screen.getByText("Use this for service accounts, rotation, and pay-as-you-go billing.")).toBeInTheDocument();
  });

  it("defaults to subscription when the modal opens for subscription-capable providers", async () => {
    const user = userEvent.setup();
    installHandlers();

    renderWithProviders(<AgentPage />);

    await user.click(screen.getByRole("button", { name: "Add auth" }));
    const dialog = await screen.findByRole("dialog");

    expect(await within(dialog).findByText("Auth type")).toBeInTheDocument();
    expect(within(dialog).getByRole("radio", { name: /Subscription/ })).toBeChecked();

    await user.click(within(dialog).getByRole("radio", { name: /API key/ }));
    expect(within(dialog).getByRole("radio", { name: /API key/ })).toBeChecked();

    await user.click(screen.getByLabelText("Amp"));
    await user.click(screen.getByLabelText("Claude Code"));
    expect(await within(dialog).findByText("Auth type")).toBeInTheDocument();
    expect(within(dialog).getByRole("radio", { name: /API key/ })).toBeChecked();
  });

  it("shows provider-specific API key help links", async () => {
    const user = userEvent.setup();
    installHandlers();

    renderWithProviders(<AgentPage />);

    await user.click(screen.getByRole("button", { name: "Add auth" }));
    const dialog = await screen.findByRole("dialog");

    await user.click(within(dialog).getByRole("radio", { name: /API key/ }));
    await user.hover(within(dialog).getByRole("button", { name: "Where to get a Codex API key" }));
    const codexLinks = await screen.findAllByRole("link", { name: "OpenAI API key management" });
    expect(codexLinks[0]).toHaveAttribute("href", "https://platform.openai.com/api-keys");

    await user.click(screen.getByLabelText("Claude Code"));
    await user.click(within(dialog).getByRole("radio", { name: /API key/ }));
    await user.hover(within(dialog).getByRole("button", { name: "Where to get a Claude Code API key" }));
    const claudeLinks = await screen.findAllByRole("link", { name: "Claude API key management" });
    expect(claudeLinks[0]).toHaveAttribute("href", "https://platform.claude.com/settings/keys");

    await user.click(screen.getByLabelText("Amp"));
    await user.hover(within(dialog).getByRole("button", { name: "Where to get a Amp API key" }));
    const ampLinks = await screen.findAllByRole("link", { name: "Amp settings" });
    expect(ampLinks[0]).toHaveAttribute("href", "https://ampcode.com/settings");

    await user.click(screen.getByLabelText("Pi"));
    await user.hover(within(dialog).getByRole("button", { name: "Where to get a Pi API key" }));
    const piLinks = await screen.findAllByRole("link", { name: "Pi dashboard" });
    expect(piLinks[0]).toHaveAttribute("href", "https://pi.dev/");
  }, 10000);

  it("does not render the agent-specific access card", async () => {
    installHandlers();

    renderWithProviders(<AgentPage />);

    expect(screen.queryByText("Agent-specific access")).not.toBeInTheDocument();
  });

  it("spreads load across the org stack from the switch", async () => {
    const user = userEvent.setup();
    installHandlers();
    let capturedBody: unknown;
    server.use(
      http.patch("/api/v1/coding-credentials/stack-settings", async ({ request }) => {
        capturedBody = await request.json();
        return HttpResponse.json({ data: { scope: "org", distribution: "spread" } });
      }),
    );

    renderWithProviders(<AgentPage />);

    const toggle = await screen.findByRole("switch", { name: "Spread load across auths" });
    expect(toggle).not.toBeChecked();

    await user.click(toggle);

    await waitFor(() => {
      expect(capturedBody).toEqual({ scope: "org", distribution: "spread" });
    });
  });

  it("describes the spread stack without priority hints", async () => {
    const user = userEvent.setup();
    installHandlers();
    server.use(
      http.get("/api/v1/coding-credentials/stack-settings", () =>
        HttpResponse.json({ data: { scope: "org", distribution: "spread" } }),
      ),
    );

    renderWithProviders(<AgentPage />);

    expect(
      await screen.findByText(
        "Personal auths run first for each user. When none are available, sessions fall back to this stack and pick at random among its healthy auths.",
      ),
    ).toBeInTheDocument();
    const toggle = screen.getByRole("switch", { name: "Spread load across auths" });
    expect(toggle).toBeChecked();
    const stack = toggle.closest("div.rounded-2xl");
    expect(stack, "switch should live inside the stack card").not.toBeNull();
    expect(within(stack as HTMLElement).getAllByText("Team seat A").length).toBeGreaterThan(0);
    expect(within(stack as HTMLElement).queryByText("Default")).not.toBeInTheDocument();

    // Ordering-only actions disappear while spreading: priority is ignored.
    await user.click(within(stack as HTMLElement).getAllByRole("button", { name: "Team seat A" })[0]);
    expect(await screen.findByRole("textbox", { name: "Name" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Remove" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Set as default" })).not.toBeInTheDocument();
  });

  it("hides the insertion point choice in the add auth modal while load is spread", async () => {
    const user = userEvent.setup();
    installHandlers();
    server.use(
      http.get("/api/v1/coding-credentials/stack-settings", () =>
        HttpResponse.json({ data: { scope: "org", distribution: "spread" } }),
      ),
    );

    renderWithProviders(<AgentPage />);

    const toggle = await screen.findByRole("switch", { name: "Spread load across auths" });
    await waitFor(() => {
      expect(toggle).toBeChecked();
    });
    await user.click(screen.getByRole("button", { name: "Add auth" }));

    expect(await screen.findByRole("textbox", { name: "Name" })).toBeInTheDocument();
    expect(screen.queryByLabelText("Insertion point")).not.toBeInTheDocument();
  });

  it("shows a shared empty state when the org fallback stack has no auths", async () => {
    installHandlers();
    server.use(
      http.get("/api/v1/coding-credentials", () =>
        HttpResponse.json({
          data: [],
          meta: {},
        }),
      ),
    );

    renderWithProviders(<AgentPage />);

    expect(await screen.findByText("No org coding auths yet")).toBeInTheDocument();
    expect(screen.getByText(/Add an org-level auth so coding-agent sessions/)).toBeInTheDocument();
  });
});

describe("reorderRows", () => {
  function makeRows(ids: string[]): CodingCredentialSummary[] {
    return ids.map((id, index) => ({
      id,
      org_id: "org-1",
      priority: index + 1,
      agent: "codex" as const,
      auth_type: "subscription" as const,
      label: id,
      scope: "org" as const,
      provider: "openai_subscription",
      status: "healthy" as const,
      is_default: index === 0,
      created_at: "2026-04-22T10:00:00Z",
      updated_at: "2026-04-22T10:00:00Z",
    }));
  }

  function ids(rows: CodingCredentialSummary[]) {
    return rows.map((row) => row.id);
  }

  it("returns the same array when source and target match", () => {
    const rows = makeRows(["a", "b", "c"]);
    expect(reorderRows(rows, "b", "b", "before")).toBe(rows);
  });

  it("drops 'before' an earlier target by inserting source above it", () => {
    const rows = makeRows(["a", "b", "c", "d"]);
    expect(ids(reorderRows(rows, "d", "b", "before"))).toEqual(["a", "d", "b", "c"]);
  });

  it("drops 'after' an earlier target by inserting source below it", () => {
    const rows = makeRows(["a", "b", "c", "d"]);
    expect(ids(reorderRows(rows, "d", "b", "after"))).toEqual(["a", "b", "d", "c"]);
  });

  it("drops 'before' a later target by inserting source above it", () => {
    const rows = makeRows(["a", "b", "c", "d"]);
    expect(ids(reorderRows(rows, "a", "c", "before"))).toEqual(["b", "a", "c", "d"]);
  });

  it("drops 'after' a later target by inserting source below it", () => {
    const rows = makeRows(["a", "b", "c", "d"]);
    expect(ids(reorderRows(rows, "a", "c", "after"))).toEqual(["b", "c", "a", "d"]);
  });

  it("returns the same array when the move would not change positions", () => {
    const rows = makeRows(["a", "b", "c"]);
    // Dropping 'b' "after" 'a' leaves the array in the same order.
    expect(reorderRows(rows, "b", "a", "after")).toBe(rows);
    // Dropping 'b' "before" 'c' likewise.
    expect(reorderRows(rows, "b", "c", "before")).toBe(rows);
  });

  it("returns the same array when source or target is missing", () => {
    const rows = makeRows(["a", "b"]);
    expect(reorderRows(rows, "missing", "a", "before")).toBe(rows);
    expect(reorderRows(rows, "a", "missing", "before")).toBe(rows);
  });
});

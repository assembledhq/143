import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { http, HttpResponse } from "msw";
import { act } from "@testing-library/react";
import { fireEvent, renderWithProviders, screen, userEvent, waitFor, within } from "@/test/test-utils";
import { server } from "@/test/mocks/server";
import { getActiveOrgId, setActiveOrgId } from "@/lib/active-org";
import PreviewSettingsPage from "./page";

const repos = [
  repo("repo-1", "assembledhq/143"),
  repo("repo-2", "assembledhq/docs"),
];

function changeFieldValue(element: HTMLElement, value: string) {
  fireEvent.change(element, { target: { value } });
}

async function renderPreviewSettingsTab(tabName: "Secret bundles") {
  renderWithProviders(<PreviewSettingsPage />);
  await userEvent.click(await screen.findByRole("tab", { name: tabName }));
}

describe("PreviewSettingsPage", () => {
  let previousOrg: string | null;
  afterEach(() => act(() => setActiveOrgId(previousOrg)));
  beforeEach(() => {
    previousOrg = getActiveOrgId();
    setActiveOrgId("org-1");
    server.use(
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/settings", () => HttpResponse.json({
        data: {
          id: "org-1",
          name: "Assembled",
          settings: { preview_auto_pool_max_active: 4, preview_session_prewarm_max_active: 0 },
          created_at: "2026-01-01T00:00:00Z",
          updated_at: "2026-01-01T00:00:00Z",
        },
      })),
      http.patch("*/api/v1/settings", async ({ request }) => {
        const body = await request.json() as { settings?: Record<string, unknown> };
        return HttpResponse.json({
          data: {
            id: "org-1",
            name: "Assembled",
            settings: {
              preview_auto_pool_max_active: body.settings?.preview_auto_pool_max_active ?? 4,
              preview_session_prewarm_max_active: body.settings?.preview_session_prewarm_max_active ?? 0,
            },
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:00:00Z",
          },
        });
      }),
    );
  });

  it("waits for the workspace before editing organization preview limits", async () => {
    setActiveOrgId(null);
    renderWithProviders(<PreviewSettingsPage />);
    const pool = await screen.findByLabelText("Concurrent auto-previews");
    expect(pool).toBeDisabled();
    expect(screen.getByLabelText("Speculative preview slots")).toBeDisabled();
    expect(screen.getByRole("tab", { name: "Secret bundles" })).toBeEnabled();
    act(() => setActiveOrgId("org-1"));
    await waitFor(() => expect(pool).toBeEnabled());
    expect(pool).toHaveValue("4");
  });

  it("renders auto-preview policies first and autosaves mode and pool changes", async () => {
    let savedPolicy: unknown;
    let savedSettings: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "off",
            session_prewarm_mode: "off",
            session_prewarm_untrusted_fork: false,
            open_pr_count: 12,
            updated_at: null,
          },
          {
            repository_id: "repo-2",
            repository_full_name: "assembledhq/docs",
            auto_mode: "warm",
            session_prewarm_mode: "cache",
            session_prewarm_untrusted_fork: false,
            open_pr_count: 3,
            updated_at: "2026-06-08T12:00:00Z",
          },
        ],
        meta: {},
      })),
      http.put("*/api/v1/repositories/repo-1/preview-policy", async ({ request }) => {
        savedPolicy = await request.json();
        return HttpResponse.json({ data: { id: "policy-1", auto_mode: "warm" } });
      }),
      http.patch("*/api/v1/settings", async ({ request }) => {
        savedSettings = await request.json();
        return HttpResponse.json({
          data: {
            id: "org-1",
            name: "Assembled",
            settings: { preview_auto_pool_max_active: 8 },
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:00:00Z",
          },
        });
      }),
    );

    renderWithProviders(<PreviewSettingsPage />);

    expect(await screen.findByRole("tab", { name: "Auto-start policy" })).toHaveAttribute("aria-selected", "true");
    expect(await screen.findAllByText("assembledhq/143")).not.toHaveLength(0);
    expect(screen.getByText(/12 open PRs/)).toBeInTheDocument();

    await userEvent.click(screen.getByRole("radio", { name: /use warm auto-preview for assembledhq\/143/i }));
    await waitFor(() => {
      expect(savedPolicy).toEqual({ auto_mode: "warm" });
    });

    const poolInput = screen.getByLabelText("Concurrent auto-previews");
    changeFieldValue(poolInput, "8");
    await waitFor(() => {
      expect(savedSettings).toEqual({ settings: { preview_auto_pool_max_active: 8 } });
    });
  });

  it("explains preview warming modes and GitHub PR publishing", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/settings", () => HttpResponse.json({
        data: {
          id: "org-1",
          name: "Assembled",
          settings: { preview_auto_pool_max_active: 4, preview_session_prewarm_max_active: 2 },
          created_at: "2026-01-01T00:00:00Z",
          updated_at: "2026-01-01T00:00:00Z",
        },
      })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "warm",
            session_prewarm_mode: "smart",
            session_prewarm_untrusted_fork: false,
            open_pr_count: 5,
            updated_at: "2026-06-08T12:00:00Z",
          },
        ],
        meta: {},
      })),
    );

    renderWithProviders(<PreviewSettingsPage />);

    expect(
      await screen.findByText(/Warm builds each PR preview, saves a resumable snapshot, then stops it/i),
    ).toBeInTheDocument();
    expect(
      screen.getByText(/On builds each PR preview and keeps it running until normal idle limits reclaim it/i),
    ).toBeInTheDocument();
    expect(await screen.findByText("assembledhq/143")).toBeInTheDocument();
    expect(
      screen.getByText(/Cache only installs dependencies ahead of time without starting the app/i),
    ).toBeInTheDocument();
    expect(
      screen.getByText(/Smart starts with cache warming and may prepare a full preview/i),
    ).toBeInTheDocument();
    expect(screen.queryByText("Forks")).not.toBeInTheDocument();
    expect(screen.queryByText("Untrusted forks")).not.toBeInTheDocument();
    expect(
      screen.getByText("Not publishing preview links to GitHub PRs"),
    ).toBeInTheDocument();
    expect(
      screen.getByText(/When enabled, 143 publishes preview URLs to both GitHub PR comments and commit statuses/i),
    ).toBeInTheDocument();
  });

  it("shows contextual reasons when publish and surface controls are disabled", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "warm",
            session_prewarm_mode: "off",
            session_prewarm_untrusted_fork: false,
            pr_preview_surfaces_enabled: false,
            github_pr_comment_enabled: true,
            github_commit_status_enabled: true,
            preview_configured: true,
            preview_success_recorded: false,
            preview_ready: false,
            preview_readiness_missing_reason:
              "Run a successful test preview before enabling GitHub PR links",
            github_pr_comment_permission_ok: true,
            github_commit_status_permission_ok: true,
            open_pr_count: 1,
            updated_at: null,
          },
        ],
        meta: {},
      })),
    );

    renderWithProviders(<PreviewSettingsPage />);

    expect(
      await screen.findByRole("switch", {
        name: /publish preview links to GitHub PRs for assembledhq\/143/i,
      }),
    ).toBeDisabled();
    expect(
      screen.getByText("Run a successful test preview before enabling GitHub PR links"),
    ).toBeInTheDocument();
    expect(screen.queryByText("Surfaces")).not.toBeInTheDocument();
    expect(
      screen.queryByRole("switch", {
        name: /enable pr comment preview link for assembledhq\/143/i,
      }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("switch", {
        name: /enable commit status preview link for assembledhq\/143/i,
      }),
    ).not.toBeInTheDocument();
  });

  it("falls back to connected repositories when preview policies are empty", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({ data: [], meta: {} })),
    );

    renderWithProviders(<PreviewSettingsPage />);

    expect(await screen.findByText("assembledhq/143")).toBeInTheDocument();
    expect(screen.queryByText("No connected repositories")).not.toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /turn off auto-preview for assembledhq\/143/i })).toBeChecked();
  });

  it("explains the platform-injected preview runtime environment", async () => {
    renderWithProviders(<PreviewSettingsPage />);

    expect(
      await screen.findByRole("heading", { name: "Runtime environment" }),
    ).toBeInTheDocument();
    expect(screen.getByText("ONEFORTYTHREE=true")).toBeInTheDocument();
    expect(screen.getByText("ONEFORTYTHREE_ENV=preview")).toBeInTheDocument();
    expect(
      screen.getByText(
        /disable background workers, schedulers, profilers, telemetry exporters, and other non-serving work/i,
      ),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("link", { name: /view preview env docs/i }),
    ).toHaveAttribute(
      "href",
      "/docs/reference/preview-config#platform-injected-environment",
    );
  });

  it("enables session prewarm policies only when speculative slots are configured", async () => {
    let savedPolicy: unknown;
    let savedSettings: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/settings", () => HttpResponse.json({
        data: {
          id: "org-1",
          name: "Assembled",
          settings: { preview_auto_pool_max_active: 4, preview_session_prewarm_max_active: 0 },
          created_at: "2026-01-01T00:00:00Z",
          updated_at: "2026-01-01T00:00:00Z",
        },
      })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "warm",
            session_prewarm_mode: "off",
            session_prewarm_untrusted_fork: false,
            open_pr_count: 5,
            updated_at: "2026-06-08T12:00:00Z",
          },
        ],
        meta: {},
      })),
      http.put("*/api/v1/repositories/repo-1/preview-policy", async ({ request }) => {
        savedPolicy = await request.json();
        return HttpResponse.json({ data: { id: "policy-1", session_prewarm_mode: "cache" } });
      }),
      http.patch("*/api/v1/settings", async ({ request }) => {
        savedSettings = await request.json();
        return HttpResponse.json({
          data: {
            id: "org-1",
            name: "Assembled",
            settings: { preview_auto_pool_max_active: 4, preview_session_prewarm_max_active: 2 },
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:00:00Z",
          },
        });
      }),
    );

    renderWithProviders(<PreviewSettingsPage />);

    expect(await screen.findByText("Set speculative preview slots above 0 to enable session prewarm.")).toBeInTheDocument();
    const slotsInput = screen.getByLabelText("Speculative preview slots");
    changeFieldValue(slotsInput, "2");
    await waitFor(() => {
      expect(savedSettings).toEqual({ settings: { preview_session_prewarm_max_active: 2 } });
    });

    await userEvent.click(screen.getByRole("radio", { name: /use cache-only session prewarm for assembledhq\/143/i }));
    await waitFor(() => {
      expect(savedPolicy).toEqual({ session_prewarm_mode: "cache" });
    });
  });

  it("does not expose untrusted fork session prewarm policy", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/settings", () => HttpResponse.json({
        data: {
          id: "org-1",
          name: "Assembled",
          settings: { preview_auto_pool_max_active: 4, preview_session_prewarm_max_active: 2 },
          created_at: "2026-01-01T00:00:00Z",
          updated_at: "2026-01-01T00:00:00Z",
        },
      })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "warm",
            session_prewarm_mode: "smart",
            session_prewarm_untrusted_fork: false,
            open_pr_count: 5,
            updated_at: "2026-06-08T12:00:00Z",
          },
        ],
        meta: {},
      })),
    );

    renderWithProviders(<PreviewSettingsPage />);

    expect(await screen.findByText("assembledhq/143")).toBeInTheDocument();
    expect(
      screen.queryByRole("switch", { name: /allow session prewarm for untrusted forks/i }),
    ).not.toBeInTheDocument();
  });

  it("groups each repository's build and publish controls in one stacked card", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "warm",
            session_prewarm_mode: "off",
            session_prewarm_untrusted_fork: false,
            open_pr_count: 5,
            updated_at: "2026-06-08T12:00:00Z",
          },
        ],
        meta: {},
      })),
    );

    renderWithProviders(<PreviewSettingsPage />);

    const repoLabel = (await screen.findAllByText("assembledhq/143"))[0];
    // Each repository renders as a single self-contained card, not a table row.
    const card = repoLabel.closest("div.rounded-md");
    expect(card).not.toBeNull();
    const cardEl = card as HTMLElement;
    // The merged card carries both the auto-build mode and the open-PR count.
    expect(within(cardEl).getByText(/5 open PRs/)).toBeInTheDocument();
    expect(
      within(cardEl).getByRole("radio", { name: /use warm auto-preview for assembledhq\/143/i }),
    ).toBeInTheDocument();
  });

  it("renders the renamed Preview settings surface and loads bundles for the selected repository", async () => {
    const bundleRequests: string[] = [];
    let apiTokenRequests = 0;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", ({ params }) => {
        bundleRequests.push(String(params.id));
        return HttpResponse.json({
          data: params.id === "repo-1" ? [bundle("bundle-1", "repo-1", "assembled-dev")] : [],
          meta: {},
        });
      }),
      http.get("*/api/v1/previews/api-tokens", () => {
        apiTokenRequests += 1;
        return HttpResponse.json({ data: [], meta: {} });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    expect(await screen.findByRole("heading", { level: 1, name: "Preview" })).toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "API tokens" })).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Runtime settings" })).not.toBeInTheDocument();
    expect((await screen.findAllByText("assembled-dev"))[0]).toBeInTheDocument();
    expect(screen.getAllByText("env DATABASE_URL")[0]).toBeInTheDocument();
    expect(bundleRequests).toContain("repo-1");
    expect(apiTokenRequests).toBe(0);
  });

  it("refetches repo-scoped bundles when the repository selection changes", async () => {
    const bundleRequests: string[] = [];
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", ({ params }) => {
        bundleRequests.push(String(params.id));
        return HttpResponse.json({
          data: params.id === "repo-2" ? [bundle("bundle-2", "repo-2", "docs-preview")] : [],
          meta: {},
        });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("combobox", { name: /filter by repository/i }));
    await userEvent.click(await screen.findByRole("option", { name: "assembledhq/docs" }));

    expect((await screen.findAllByText("docs-preview"))[0]).toBeInTheDocument();
    expect(bundleRequests).toEqual(expect.arrayContaining(["repo-1", "repo-2"]));
  });

  it("creates and deletes preview secret bundles through repository-scoped APIs", async () => {
    let savedBody: unknown;
    let deletedPath = "";
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({
        data: [bundle("bundle-1", "repo-1", "assembled-dev")],
        meta: {},
      })),
      http.post("*/api/v1/repositories/repo-1/preview-secret-bundles", async ({ request }) => {
        savedBody = await request.json();
        return HttpResponse.json({ data: bundle("bundle-2", "repo-1", "staging") });
      }),
      http.delete("*/api/v1/repositories/repo-1/preview-secret-bundles/:name", ({ request }) => {
        deletedPath = new URL(request.url).pathname;
        return new HttpResponse(null, { status: 204 });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));
    changeFieldValue(screen.getByLabelText("Bundle name"), "staging");
    changeFieldValue(screen.getByLabelText("Secret name"), "API_TOKEN");
    changeFieldValue(screen.getByLabelText("Secret value"), "super-secret");
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    await waitFor(() => {
      expect(savedBody).toEqual({
        name: "staging",
        source: { type: "managed", values: { API_TOKEN: "super-secret" } },
        outputs: [{ type: "env", values: { API_TOKEN: "secret:API_TOKEN" } }],
        exposure_policy: "preview_runtime",
      });
    });

    expect(screen.queryByRole("button", { name: /test assembled-dev/i })).not.toBeInTheDocument();

    await userEvent.click(screen.getAllByRole("button", { name: /delete assembled-dev/i })[0]);
    await userEvent.click(await screen.findByRole("button", { name: "Delete bundle" }));
    await waitFor(() => {
      expect(deletedPath).toBe("/api/v1/repositories/repo-1/preview-secret-bundles/assembled-dev");
    });
    expect(screen.queryByText("super-secret")).not.toBeInTheDocument();
  }, 10000);

  it("lets users choose the bundle repository inside the create dialog", async () => {
    let savedPath = "";
    let savedBody: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.post("*/api/v1/repositories/repo-2/preview-secret-bundles", async ({ request }) => {
        savedPath = new URL(request.url).pathname;
        savedBody = await request.json();
        return HttpResponse.json({ data: bundle("bundle-2", "repo-2", "docs-preview") });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));
    await userEvent.click(screen.getByRole("combobox", { name: "Bundle repository" }));
    await userEvent.click(await screen.findByRole("option", { name: "assembledhq/docs" }));
    changeFieldValue(screen.getByLabelText("Bundle name"), "docs-preview");
    changeFieldValue(screen.getByLabelText("Secret name"), "API_TOKEN");
    changeFieldValue(screen.getByLabelText("Secret value"), "super-secret");
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    await waitFor(() => {
      expect(savedPath).toBe("/api/v1/repositories/repo-2/preview-secret-bundles");
    });
    expect(savedBody).toMatchObject({ name: "docs-preview" });
  }, 10000);

  it("uses delivery tabs to choose environment variables or a pasted secret file", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));

    expect(screen.getByRole("tablist", { name: "Bundle output editor" })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Environment variables" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tab", { name: "Secret file" })).toHaveAttribute("aria-selected", "false");
    expect(screen.getByText("Stored secrets")).toBeInTheDocument();
    expect(screen.getByText(/Each secret name becomes an environment variable/i)).toBeInTheDocument();
    expect(screen.queryByLabelText("Secret file contents")).not.toBeInTheDocument();
    expect(screen.queryByText(/Send as env var/i)).not.toBeInTheDocument();
    expect(screen.getByLabelText("Stored secrets help")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("tab", { name: "Secret file" }));

    expect(screen.getByRole("tab", { name: "Secret file" })).toHaveAttribute("aria-selected", "true");
    expect(screen.queryByText("Stored secrets")).not.toBeInTheDocument();
    expect(screen.getByLabelText("Secret file path")).toBeInTheDocument();
    expect(screen.getByLabelText("Secret file type")).toBeInTheDocument();
    expect(screen.getByLabelText("Secret file contents")).toBeInTheDocument();
    expect(screen.getByText(/Paste the exact file that the preview app expects/i)).toBeInTheDocument();
  });

  it("stores a pasted secret file without exposing it as environment variables", async () => {
    let savedBody: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.post("*/api/v1/repositories/repo-1/preview-secret-bundles", async ({ request }) => {
        savedBody = await request.json();
        return HttpResponse.json({ data: bundle("bundle-2", "repo-1", "file-only") });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));
    changeFieldValue(screen.getByLabelText("Bundle name"), "file-only");
    await userEvent.click(screen.getByRole("tab", { name: "Secret file" }));
    changeFieldValue(screen.getByLabelText("Secret file path"), "development.conf.json");
    changeFieldValue(screen.getByLabelText("Secret file contents"), '{"token":"super-secret"}');
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    await waitFor(() => {
      expect(savedBody).toEqual({
        name: "file-only",
        source: { type: "managed", values: { SECRET_FILE_CONTENT: '{"token":"super-secret"}' } },
        outputs: [{
          type: "file",
          path: "development.conf.json",
          format: "raw",
          value: "secret:SECRET_FILE_CONTENT",
        }],
        exposure_policy: "preview_runtime",
      });
    });
  }, 10000);

  it("saves multiple environment variables and one secret file in the same bundle", async () => {
    let savedBody: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.post("*/api/v1/repositories/repo-1/preview-secret-bundles", async ({ request }) => {
        savedBody = await request.json();
        return HttpResponse.json({ data: bundle("bundle-2", "repo-1", "mixed") });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));
    changeFieldValue(screen.getByLabelText("Bundle name"), "mixed");
    changeFieldValue(screen.getByLabelText("Secret name"), "DATABASE_URL");
    changeFieldValue(screen.getByLabelText("Secret value"), "postgres://dev");
    await userEvent.click(screen.getByRole("button", { name: "Add value" }));
    changeFieldValue(screen.getByLabelText("Secret name 2"), "GOOGLE_DRIVE_REFRESH_TOKEN");
    changeFieldValue(screen.getByLabelText("Secret value 2"), "refresh-token");
    await userEvent.click(screen.getByRole("tab", { name: "Secret file" }));
    changeFieldValue(screen.getByLabelText("Secret file path"), "development.conf");
    changeFieldValue(screen.getByLabelText("Secret file contents"), '{"api":"secret"}');
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    await waitFor(() => {
      expect(savedBody).toEqual({
        name: "mixed",
        source: {
          type: "managed",
          values: {
            DATABASE_URL: "postgres://dev",
            GOOGLE_DRIVE_REFRESH_TOKEN: "refresh-token",
            SECRET_FILE_CONTENT: '{"api":"secret"}',
          },
        },
        outputs: [
          {
            type: "env",
            values: {
              DATABASE_URL: "secret:DATABASE_URL",
              GOOGLE_DRIVE_REFRESH_TOKEN: "secret:GOOGLE_DRIVE_REFRESH_TOKEN",
            },
          },
          {
            type: "file",
            path: "development.conf",
            format: "raw",
            value: "secret:SECRET_FILE_CONTENT",
          },
        ],
        exposure_policy: "preview_runtime",
      });
    });
  }, 10000);

  it("uses the shared tooltip for disabled Save guidance", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));
    changeFieldValue(screen.getByLabelText("Bundle name"), "no-outputs");
    await userEvent.click(screen.getByRole("tab", { name: "Secret file" }));
    changeFieldValue(screen.getByLabelText("Secret file path"), "development.conf.json");

    // Save is disabled until the selected secret-file delivery method is configured.
    expect(screen.getByRole("button", { name: /save/i })).toBeDisabled();
    expect(screen.getByRole("button", { name: /save/i })).not.toHaveAttribute("title");

    await userEvent.hover(screen.getByText("Save").closest("span")!);
    expect(await screen.findByRole("tooltip")).toHaveTextContent("Paste the secret file contents before saving");
  }, 10000);

  it("shows tooltip guidance when Save is disabled in env mode with no filled values", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));
    changeFieldValue(screen.getByLabelText("Bundle name"), "my-bundle");

    expect(screen.getByRole("tab", { name: "Environment variables" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("button", { name: /save/i })).toBeDisabled();

    await userEvent.hover(screen.getByText("Save").closest("span")!);
    expect(await screen.findByRole("tooltip")).toHaveTextContent("Add at least one environment variable or secret file");
  });

  it("allows editing a bundle that has both env and file outputs", async () => {
    const dualBundle = {
      id: "bundle-dual",
      repository_id: "repo-1",
      name: "dual-delivery",
      source_type: "managed",
      exposure_policy: "preview_runtime",
      outputs: [
        { type: "env", env: ["API_TOKEN"] },
        { type: "file", path: "config.json", format: "json" },
      ],
      created_by_user_id: "user-1",
      created_at: "2026-05-27T00:00:00Z",
    };

    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () =>
        HttpResponse.json({ data: [dualBundle], meta: {} }),
      ),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit dual-delivery/i }))[0]);

    expect(screen.getByText(/Add one or more environment variables and optionally one generated file/i)).toBeInTheDocument();
    expect(screen.queryByText(/the other will be removed on save/i)).not.toBeInTheDocument();
  });

  it("keeps the file-preservation hint available when editing a file bundle", async () => {
    const fileBundle = {
      id: "bundle-file",
      repository_id: "repo-1",
      name: "file-bundle",
      source_type: "managed",
      exposure_policy: "preview_runtime",
      outputs: [{ type: "file", path: "config.json", format: "json" }],
      created_by_user_id: "user-1",
      created_at: "2026-05-27T00:00:00Z",
    };

    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () =>
        HttpResponse.json({ data: [fileBundle], meta: {} }),
      ),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit file-bundle/i }))[0]);

    expect(screen.getByText(/leave the file contents blank/i)).toBeInTheDocument();

    await userEvent.click(screen.getByRole("tab", { name: "Environment variables" }));

    expect(screen.getByText(/leave the file contents blank/i)).toBeInTheDocument();
  });

  it("rejects invalid JSON in secret file contents when format is JSON", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));
    changeFieldValue(screen.getByLabelText("Bundle name"), "bad-json");
    await userEvent.click(screen.getByRole("tab", { name: "Secret file" }));
    changeFieldValue(screen.getByLabelText("Secret file path"), "config.json");
    await chooseSecretFileType("JSON");
    changeFieldValue(screen.getByLabelText("Secret file contents"), "not valid json{{");
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    expect(await screen.findByText(/must be valid JSON/i)).toBeInTheDocument();
  });

  it("debounces JSON validation while editing secret file contents", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click(await screen.findByRole("button", { name: /new bundle/i }));
    changeFieldValue(screen.getByLabelText("Bundle name"), "json-file");
    await userEvent.click(screen.getByRole("tab", { name: "Secret file" }));
    changeFieldValue(screen.getByLabelText("Secret file path"), "config.json");
    await chooseSecretFileType("JSON");

    vi.useFakeTimers();
    try {
      changeFieldValue(screen.getByLabelText("Secret file contents"), "not valid json{{");
      await act(async () => {
        await vi.advanceTimersByTimeAsync(400);
      });
      expect(screen.getByText(/must be valid JSON/i)).toBeInTheDocument();

      changeFieldValue(screen.getByLabelText("Secret file contents"), '{"token":"ok"}');
      await act(async () => {
        await vi.advanceTimersByTimeAsync(400);
      });
      expect(screen.queryByText(/must be valid JSON/i)).not.toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it("edits a preview secret bundle via the patch endpoint", async () => {
    let patchedBody: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({
        data: [bundle("bundle-1", "repo-1", "assembled-dev")],
        meta: {},
      })),
      http.patch("*/api/v1/preview-secret-bundles/:bundleId", async ({ request }) => {
        patchedBody = await request.json();
        return HttpResponse.json({ data: bundle("bundle-1", "repo-1", "assembled-dev") });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit assembled-dev/i }))[0]);
    // In edit mode the key is pre-filled from the existing bundle outputs; only the value needs re-entry.
    changeFieldValue(screen.getByLabelText("Secret value"), "new-secret");
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    await waitFor(() => {
      expect(patchedBody).toMatchObject({
        name: "assembled-dev",
        source: { type: "managed", values: { DATABASE_URL: "new-secret" } },
        outputs: [{ type: "env", values: { DATABASE_URL: "secret:DATABASE_URL" } }],
        exposure_policy: "preview_runtime",
      });
    });
  }, 10000);

  it("preserves leading mask characters when replacing an existing environment secret", async () => {
    let patchedBody: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({
        data: [bundle("bundle-1", "repo-1", "assembled-dev")],
        meta: {},
      })),
      http.patch("*/api/v1/preview-secret-bundles/:bundleId", async ({ request }) => {
        patchedBody = await request.json();
        return HttpResponse.json({ data: bundle("bundle-1", "repo-1", "assembled-dev") });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit assembled-dev/i }))[0]);
    await userEvent.click(screen.getByLabelText("Secret value"));
    changeFieldValue(screen.getByLabelText("Secret value"), "********TOKEN");
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    await waitFor(() => {
      expect(patchedBody).toMatchObject({
        source: { type: "managed", values: { DATABASE_URL: "********TOKEN" } },
      });
    });
  }, 10000);

  it("preserves existing secret file contents when editing file bundle metadata", async () => {
    let patchedBody: unknown;
    const fileBundle = {
      id: "bundle-file",
      repository_id: "repo-1",
      name: "file-bundle",
      source_type: "managed",
      exposure_policy: "preview_runtime",
      outputs: [{ type: "file", path: "config.json", format: "json" }],
      created_by_user_id: "user-1",
      created_at: "2026-05-27T00:00:00Z",
    };

    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () =>
        HttpResponse.json({ data: [fileBundle], meta: {} }),
      ),
      http.patch("*/api/v1/preview-secret-bundles/:bundleId", async ({ request }) => {
        patchedBody = await request.json();
        return HttpResponse.json({ data: fileBundle });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit file-bundle/i }))[0]);
    changeFieldValue(screen.getByLabelText("Secret file path"), "development.conf.json");
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    await waitFor(() => {
      expect(patchedBody).toEqual({
        name: "file-bundle",
        outputs: [{
          type: "file",
          path: "development.conf.json",
          format: "json",
          value: "secret:SECRET_FILE_CONTENT",
        }],
        exposure_policy: "preview_runtime",
      });
    });
  }, 10000);

  it("preserves leading mask lines when replacing existing secret file contents", async () => {
    let patchedBody: unknown;
    const fileBundle = {
      id: "bundle-file",
      repository_id: "repo-1",
      name: "file-bundle",
      source_type: "managed",
      exposure_policy: "preview_runtime",
      outputs: [{ type: "file", path: "config.json", format: "raw" }],
      created_by_user_id: "user-1",
      created_at: "2026-05-27T00:00:00Z",
    };

    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () =>
        HttpResponse.json({ data: [fileBundle], meta: {} }),
      ),
      http.patch("*/api/v1/preview-secret-bundles/:bundleId", async ({ request }) => {
        patchedBody = await request.json();
        return HttpResponse.json({ data: fileBundle });
      }),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit file-bundle/i }))[0]);
    await userEvent.click(screen.getByLabelText("Secret file contents"));
    changeFieldValue(screen.getByLabelText("Secret file contents"), "********\n********\n********\nactual-content");
    await userEvent.click(screen.getByRole("button", { name: /save/i }));

    await waitFor(() => {
      expect(patchedBody).toMatchObject({
        source: { type: "managed", values: { SECRET_FILE_CONTENT: "********\n********\n********\nactual-content" } },
      });
    });
  }, 10000);

  it("reveals existing secret file contents on explicit request", async () => {
    const fileBundle = {
      id: "bundle-file",
      repository_id: "repo-1",
      name: "file-bundle",
      source_type: "managed",
      exposure_policy: "preview_runtime",
      outputs: [{ type: "file", path: "config.json", format: "json" }],
      created_by_user_id: "user-1",
      created_at: "2026-05-27T00:00:00Z",
    };

    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () =>
        HttpResponse.json({ data: [fileBundle], meta: {} }),
      ),
      http.post("*/api/v1/preview-secret-bundles/bundle-file/reveal", () =>
        HttpResponse.json({
          data: {
            bundle: fileBundle,
            source: { type: "managed", values: { SECRET_FILE_CONTENT: '{"token":"super-secret"}' } },
            outputs: [{ type: "file", path: "config.json", format: "json", value: "secret:SECRET_FILE_CONTENT" }],
          },
        }),
      ),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit file-bundle/i }))[0]);

    expect(screen.getByLabelText("Secret file contents")).toHaveValue("********\n********\n********");
    expect(screen.getByLabelText("Secret file contents")).toHaveClass("[-webkit-text-security:disc]");

    expect(screen.queryByRole("button", { name: "Reveal contents" })).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Reveal secret file contents" }));

    await waitFor(() => {
      expect(screen.getByLabelText("Secret file contents")).toHaveValue('{"token":"super-secret"}');
    });
  }, 10000);

  it("reveals existing environment variable contents on explicit request", async () => {
    const envBundle = bundle("bundle-env", "repo-1", "env-bundle");

    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () =>
        HttpResponse.json({ data: [envBundle], meta: {} }),
      ),
      http.post("*/api/v1/preview-secret-bundles/bundle-env/reveal", () =>
        HttpResponse.json({
          data: {
            bundle: envBundle,
            source: { type: "managed", values: { DATABASE_URL: "postgres://secret-url" } },
            outputs: [{ type: "env", values: { DATABASE_URL: "secret:DATABASE_URL" } }],
          },
        }),
      ),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit env-bundle/i }))[0]);

    expect(screen.getByLabelText("Secret value")).toHaveValue("********");
    expect(screen.getByLabelText("Secret value")).toHaveAttribute("type", "password");

    await userEvent.click(screen.getByRole("button", { name: "Reveal secret value DATABASE_URL" }));

    await waitFor(() => {
      expect(screen.getByLabelText("Secret value")).toHaveValue("postgres://secret-url");
    });
  }, 10000);

  it("shows an error when the environment variable reveal API call fails", async () => {
    const envBundle = bundle("bundle-env-err", "repo-1", "env-bundle-err");

    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () =>
        HttpResponse.json({ data: [envBundle], meta: {} }),
      ),
      http.post("*/api/v1/preview-secret-bundles/bundle-env-err/reveal", () =>
        HttpResponse.json({ error: { code: "FORBIDDEN", message: "Access denied" } }, { status: 403 }),
      ),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit env-bundle-err/i }))[0]);

    await userEvent.click(screen.getByRole("button", { name: "Reveal secret value DATABASE_URL" }));

    await waitFor(() => {
      expect(screen.getByText("Access denied")).toBeInTheDocument();
    });
  }, 10000);

  it("does not show a Test bundle action inside the edit dialog", async () => {
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/repo-1/preview-secret-bundles", () => HttpResponse.json({
        data: [bundle("bundle-1", "repo-1", "assembled-dev")],
        meta: {},
      })),
    );

    await renderPreviewSettingsTab("Secret bundles");

    await userEvent.click((await screen.findAllByRole("button", { name: /edit assembled-dev/i }))[0]);

    expect(screen.queryByRole("button", { name: "Test bundle" })).not.toBeInTheDocument();
  });

  it("starts a policy test preview with the selected preview config", async () => {
    let testPreviewBody: unknown;
    let resolveTestPreview: () => void;
    const testPreviewStarted = new Promise<void>((resolve) => {
      resolveTestPreview = resolve;
    });

    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "off",
            session_prewarm_mode: "off",
            session_prewarm_untrusted_fork: false,
            pr_preview_surfaces_enabled: false,
            github_pr_comment_enabled: true,
            github_commit_status_enabled: true,
            preview_configured: true,
            preview_success_recorded: false,
            preview_config_names: ["web", "admin"],
            preview_config_default_name: "web",
            preview_config_requires_selection: true,
            preview_ready: false,
            preview_readiness_missing_reason:
              "Select a preview config and run a successful test preview before enabling GitHub PR links",
            github_pr_comment_permission_ok: true,
            github_commit_status_permission_ok: true,
            open_pr_count: 1,
            updated_at: null,
          },
        ],
        meta: {},
      })),
      http.post("*/api/v1/repositories/repo-1/preview-policy/test-preview", async ({ request }) => {
        testPreviewBody = await request.json();
        await testPreviewStarted;
        return HttpResponse.json({
          data: {
            target_id: "target-1",
            repository_id: "repo-1",
            branch: "main",
            commit_sha: "abc",
            status: "target_created",
            stable_url: "https://app.143.dev/previews/target-1",
            preview_url: null,
            expires_at: null,
            resumable: false,
          },
        });
      }),
    );

    renderWithProviders(<PreviewSettingsPage />);

    expect(await screen.findAllByText("assembledhq/143")).not.toHaveLength(0);
    await userEvent.click(await screen.findByRole("button", { name: /test preview/i }));
    expect(
      await screen.findByRole("button", { name: /testing preview/i }),
    ).toBeDisabled();
    resolveTestPreview!();

    await waitFor(() => {
      expect(testPreviewBody).toEqual({ preview_config_name: "web" });
    });
  });

  it("toggles GitHub PR publishing with both publish surfaces enabled", async () => {
    let savedPolicy: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "warm",
            session_prewarm_mode: "off",
            pr_preview_surfaces_enabled: true,
            github_pr_comment_enabled: true,
            github_commit_status_enabled: true,
            preview_configured: true,
            preview_success_recorded: true,
            preview_ready: true,
            github_pr_comment_permission_ok: true,
            github_commit_status_permission_ok: true,
            open_pr_count: 2,
            updated_at: "2026-06-08T12:00:00Z",
          },
        ],
        meta: {},
      })),
      http.put("*/api/v1/repositories/repo-1/preview-policy", async ({ request }) => {
        savedPolicy = await request.json();
        return HttpResponse.json({ data: { id: "policy-1" } });
      }),
    );

    renderWithProviders(<PreviewSettingsPage />);

    const publishSwitch = await screen.findByRole("switch", {
      name: /publish preview links to github prs for assembledhq\/143/i,
    });
    expect(screen.queryByText("Surfaces")).not.toBeInTheDocument();
    await userEvent.click(publishSwitch);
    await waitFor(() => {
      expect(savedPolicy).toEqual({
        pr_preview_surfaces_enabled: false,
        github_pr_comment_enabled: true,
        github_commit_status_enabled: true,
      });
    });
  });

  it("persists the selected build profile to the repository policy", async () => {
    let savedPolicy: unknown;
    server.use(
      http.get("*/api/v1/repositories", () => HttpResponse.json({ data: repos, meta: {} })),
      http.get("*/api/v1/repositories/:id/preview-secret-bundles", () => HttpResponse.json({ data: [], meta: {} })),
      http.get("*/api/v1/previews/policies", () => HttpResponse.json({
        data: [
          {
            repository_id: "repo-1",
            repository_full_name: "assembledhq/143",
            auto_mode: "warm",
            session_prewarm_mode: "off",
            pr_preview_surfaces_enabled: false,
            github_pr_comment_enabled: true,
            github_commit_status_enabled: true,
            preview_configured: true,
            preview_success_recorded: true,
            preview_config_names: ["web", "admin"],
            preview_config_default_name: "web",
            preview_ready: true,
            github_pr_comment_permission_ok: true,
            github_commit_status_permission_ok: true,
            open_pr_count: 1,
            updated_at: null,
          },
        ],
        meta: {},
      })),
      http.put("*/api/v1/repositories/repo-1/preview-policy", async ({ request }) => {
        savedPolicy = await request.json();
        return HttpResponse.json({ data: { id: "policy-1" } });
      }),
    );

    renderWithProviders(<PreviewSettingsPage />);

    await userEvent.click(
      await screen.findByRole("combobox", { name: /select build profile for assembledhq\/143/i }),
    );
    await userEvent.click(await screen.findByRole("option", { name: "admin" }));
    await waitFor(() => {
      expect(savedPolicy).toEqual({ preview_config_name: "admin" });
    });
  });

});

function repo(id: string, fullName: string) {
  return {
    id,
    org_id: "org-1",
    integration_id: "int-1",
    github_id: id === "repo-1" ? 1 : 2,
    full_name: fullName,
    default_branch: "main",
    private: false,
    clone_url: `https://github.com/${fullName}.git`,
    installation_id: 10,
    status: "active",
    settings: {},
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  };
}

function bundle(id: string, repositoryId: string, name: string) {
  return {
    id,
    repository_id: repositoryId,
    name,
    source_type: "managed",
    exposure_policy: "preview_runtime",
    outputs: [{ type: "env", env: ["DATABASE_URL"] }],
    created_by_user_id: "user-1",
    created_at: "2026-05-27T00:00:00Z",
  };
}

async function chooseSecretFileType(optionName: string) {
  await userEvent.click(screen.getByRole("combobox", { name: "Secret file type" }));
  await userEvent.click(await screen.findByRole("option", { name: optionName }));
}

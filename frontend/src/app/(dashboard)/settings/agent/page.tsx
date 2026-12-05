"use client";

import Link from "next/link";
import { useMemo, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound, Plus, ShieldAlert, Trash2 } from "lucide-react";
import { notify as toast } from "@/lib/notify";
import { api } from "@/lib/api";
import { getActiveOrgSelectionVersion, isCurrentWorkspace, WORKSPACE_CHANGED_MESSAGE } from "@/lib/active-org";
import { useWorkspaceSettings } from "@/hooks/use-workspace-settings";
import {
  apiKeyHelp,
  DEFAULT_OPENCODE_BACKING_PROVIDER,
  detectOpenCodeKeyPreset,
  OPENCODE_BACKING_PROVIDER_OPTIONS,
  OPENCODE_US_INFERENCE_HELP_TEXT,
  openCodeAgentDefaults,
  openCodeCredentialLabel,
  openCodeDefaultModelForBackingProvider,
  openCodeModelsForBackingProvider,
  ORG_PROVIDER_OPTIONS,
  type OpenCodeBackingProvider,
} from "@/lib/coding-auth-metadata";
import { captureError } from "@/lib/errors";
import { useAuth } from "@/hooks/use-auth";
import {
  AVAILABLE_CLAUDE_CODE_MODELS,
  AVAILABLE_CODEX_MODELS,
  AVAILABLE_AMP_MODES,
  AVAILABLE_PI_MODELS,
  PI_MODEL_CLAUDE_OPUS_48,
} from "@/lib/model-constants";
import { CODING_AGENT_REASONING_OPTIONS_BY_AGENT, toCodingAgentReasoningEffort } from "@/lib/coding-agent-reasoning";
import { getOrgDefaultCodingAgentModel, getOrgDefaultCodingAgentReasoning } from "@/lib/org-coding-agent-defaults";
import { queryKeys } from "@/lib/query-keys";
import type { AgentCapabilityDefinition, AgentCapabilityGrant, CodingCredentialDistribution, CodingCredentialStackSettings, CodingCredentialSummary, ListResponse, OrgSettings, SingleResponse } from "@/lib/types";
import { CodingAuthStack } from "@/components/coding-auth-stack";
import { EmptyState } from "@/components/empty-state";
import { AGENTS_BY_KEY } from "@/lib/agents";
import { OpenCodeCustomModelField } from "@/components/opencode-custom-model-field";
import { PageContainer } from "@/components/page-container";
import { PageHeader } from "@/components/page-header";
import { SettingsLastActivity } from "@/components/settings/settings-last-activity";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { APIKeyHelpTooltip } from "@/components/api-key-help-tooltip";
import { CapabilityInfoTooltip } from "@/components/capability-info-tooltip";
import { CodingAuthDialog } from "@/components/coding-auth-dialog";
import { Card, CardContent } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { CodexDeviceCodeModal } from "@/components/codex-device-code-modal";
import { ClaudeCodeAuthModal } from "@/components/claude-code-auth-modal";
import { capabilityAccessFor, normalizeCapabilityGrants, recommendedDefaultGrants } from "@/components/automation-capabilities-editor";
import { capitalizeWords } from "@/lib/utils";
import { reorderRows } from "./credential-row-order";

type ModalProvider = "codex" | "claude_code" | "amp" | "pi" | "opencode";
type AddFlowAuthType = "subscription" | "api_key";
type InsertionMode = "make_default" | "next_fallback";

const PROVIDER_OPTIONS = ORG_PROVIDER_OPTIONS;

function authStatusTone(status: CodingCredentialSummary["status"]) {
  switch (status) {
    case "healthy":
      return "text-success";
    case "rate_limited":
      return "text-warning";
    case "needs_reauth":
    case "invalid":
      return "text-destructive";
    default:
      return "text-muted-foreground";
  }
}

function moveRows(rows: CodingCredentialSummary[], id: string, direction: "up" | "down") {
  const index = rows.findIndex((row) => row.id === id);
  if (index === -1) return rows;
  const targetIndex = direction === "up" ? Math.max(0, index - 1) : Math.min(rows.length - 1, index + 1);
  if (index === targetIndex) return rows;
  const next = [...rows];
  const [row] = next.splice(index, 1);
  next.splice(targetIndex, 0, row);
  return next;
}

function defaultCredential(rows: CodingCredentialSummary[]) {
  return rows.find((row) => row.status === "healthy") ?? rows[0];
}

function moveRowToTop(rows: CodingCredentialSummary[], id: string) {
  const index = rows.findIndex((row) => row.id === id);
  if (index <= 0) return rows;
  const next = [...rows];
  const [row] = next.splice(index, 1);
  next.unshift(row);
  return next;
}


function defaultLabel(provider: ModalProvider, authType: AddFlowAuthType) {
  switch (provider) {
    case "codex":
      return authType === "subscription" ? "Codex subscription" : "Codex API key";
    case "claude_code":
      return authType === "subscription" ? "Claude Code subscription" : "Claude Code API key";
    case "amp":
      return "Amp API key";
    case "pi":
      return "Pi API key";
    case "opencode":
      return "OpenCode API key";
    default:
      return "Coding auth";
  }
}

function OrgAuthsHeader({ showReorderHint, spreadLoad }: { showReorderHint?: boolean; spreadLoad?: boolean }) {
  return (
    <div className="space-y-1.5">
      <h2 className="text-xs font-medium text-foreground">Organization-wide auths</h2>
      <div
        className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between"
        data-testid="org-auths-description-row"
      >
        <p className="text-xs text-muted-foreground">
          {spreadLoad ? (
            "Personal auths run first for each user. When none are available, sessions fall back to this stack and pick at random among its healthy auths."
          ) : (
            <>
              Personal auths run first for each user. When none are available, sessions fall back to this stack, running top to bottom.
              {showReorderHint && " Move the auth you want to prefer higher in the list."}
            </>
          )}
        </p>
        <div className="flex flex-wrap gap-2">
          <Button asChild variant="outline" size="sm">
            <Link href="/settings/account">View personal auths</Link>
          </Button>
        </div>
      </div>
    </div>
  );
}

export default function AgentPage() {
  const queryClient = useQueryClient();
  const { user } = useAuth();
  const isAdmin = user?.role === "admin";

  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [addOpen, setAddOpen] = useState(false);
  const [showCodexModal, setShowCodexModal] = useState(false);
  const [showClaudeModal, setShowClaudeModal] = useState(false);
  const [provider, setProvider] = useState<ModalProvider>("codex");
  const [authType, setAuthType] = useState<AddFlowAuthType>("subscription");
  const [label, setLabel] = useState("");
  const [apiKey, setApiKey] = useState("");
  const [insertionMode, setInsertionMode] = useState<InsertionMode>("next_fallback");
  const [renameValue, setRenameValue] = useState("");
  const [ampMode, setAmpMode] = useState<string>(AVAILABLE_AMP_MODES[0] ?? "smart");
  const [piModel, setPiModel] = useState<string>(PI_MODEL_CLAUDE_OPUS_48);
  const [openCodeBackingProvider, setOpenCodeBackingProvider] = useState<OpenCodeBackingProvider>(DEFAULT_OPENCODE_BACKING_PROVIDER);
  const [openCodeBackingProviderTouched, setOpenCodeBackingProviderTouched] = useState(false);
  const [openCodeModel, setOpenCodeModel] = useState<string>(openCodeDefaultModelForBackingProvider(DEFAULT_OPENCODE_BACKING_PROVIDER));
  const [openCodeModelTouched, setOpenCodeModelTouched] = useState(false);
  const [openCodeCustomModel, setOpenCodeCustomModel] = useState("");
  const openCodeKeyDetection = useMemo(
    () => provider === "opencode" ? detectOpenCodeKeyPreset(apiKey) : null,
    [apiKey, provider],
  );
  const effectiveOpenCodeBackingProvider = provider === "opencode" && !openCodeBackingProviderTouched
    ? openCodeKeyDetection?.provider ?? openCodeBackingProvider
    : openCodeBackingProvider;
  const openCodeModelOptions = useMemo(() => openCodeModelsForBackingProvider(effectiveOpenCodeBackingProvider), [effectiveOpenCodeBackingProvider]);
  const effectiveOpenCodeModel = !openCodeModelTouched
    ? openCodeDefaultModelForBackingProvider(effectiveOpenCodeBackingProvider)
    : (
        openCodeModelOptions.includes(openCodeModel)
          ? openCodeModel
          : openCodeDefaultModelForBackingProvider(effectiveOpenCodeBackingProvider)
      );

  const { data: codingCredentialsResponse } = useQuery<ListResponse<CodingCredentialSummary>>({
    queryKey: queryKeys.codingCredentials.list("org"),
    queryFn: () => api.codingCredentials.list("org"),
  });
  const rows = useMemo(() => codingCredentialsResponse?.data ?? [], [codingCredentialsResponse?.data]);

  const { data: stackSettingsResponse } = useQuery<SingleResponse<CodingCredentialStackSettings>>({
    queryKey: queryKeys.codingCredentials.stackSettings("org"),
    queryFn: () => api.codingCredentials.getStackSettings("org"),
  });
  const distribution: CodingCredentialDistribution = stackSettingsResponse?.data.distribution ?? "ordered";
  const spreadLoad = distribution === "spread";
  const selected = rows.find((row) => row.id === selectedId) ?? null;

  const { organization } = useWorkspaceSettings();
  const settings = (organization?.settings ?? {}) as OrgSettings;
  const defaultAgent = settings.default_agent_type ?? "codex";
  const canRepairDefault = selected && selected.id === defaultCredential(rows)?.id && selected.agent !== defaultAgent;

  const { data: capabilityCatalogResponse } = useQuery<ListResponse<AgentCapabilityDefinition>>({
    queryKey: queryKeys.settings.agentCapabilityCatalog,
    queryFn: () => api.settings.getAgentCapabilities(),
  });
  const capabilityCatalog = useMemo(() => capabilityCatalogResponse?.data ?? [], [capabilityCatalogResponse?.data]);

  const { data: capabilityPolicyResponse } = useQuery({
    queryKey: queryKeys.settings.agentCapabilities,
    queryFn: () => api.settings.getAgentCapabilityPolicy(),
  });
  const capabilityGrants = useMemo(() => {
    const stored = capabilityPolicyResponse?.data?.capabilities ?? [];
    // No policy configured yet → seed the recommended defaults so the toggles
    // reflect sensible on-by-default capabilities. Once a policy exists, honor
    // it exactly (a capability absent from the policy stays off).
    if (stored.length === 0) {
      return recommendedDefaultGrants(capabilityCatalog);
    }
    return normalizeCapabilityGrants(capabilityCatalog, stored);
  }, [capabilityCatalog, capabilityPolicyResponse?.data?.capabilities]);

  const capabilityMutation = useMutation({
    mutationFn: (nextGrants: AgentCapabilityGrant[]) => api.settings.updateAgentCapabilityPolicy(nextGrants),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.settings.agentCapabilities });
      toast.success("Default capabilities updated");
    },
    onError: (error) => {
      captureError(error, { feature: "agent-capabilities-update" });
      toast.error("Could not update default capabilities");
    },
  });

  const defaultsMutation = useMutation({
    mutationFn: (patch: Partial<OrgSettings>) => api.settings.update({ settings: patch }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.settings.all });
      toast.success("Organization coding-agent defaults updated");
    },
    onError: (error) => {
      captureError(error, { feature: "organization-coding-agent-defaults-update" });
      toast.error("Could not update organization coding-agent defaults");
    },
  });
  function setCapabilityEnabled(definition: AgentCapabilityDefinition, enabled: boolean) {
    if (enabled && definition.risk === "high") {
      const confirmed = window.confirm(`${definition.display_name} is high-risk. Changes apply to future runs only.`);
      if (!confirmed) return;
    }
    const next = capabilityGrants.map((grant) => (
      grant.capability_id === definition.id
        ? { ...grant, enabled, access_level: capabilityAccessFor(definition) }
        : grant
    ));
    capabilityMutation.mutate(next);
  }

  const distributionMutation = useMutation({
    mutationFn: (next: CodingCredentialDistribution) =>
      api.codingCredentials.updateStackSettings({ scope: "org", distribution: next }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.codingCredentials.all });
    },
    onError: (error) => {
      captureError(error, { feature: "coding-auth-distribution" });
      toast.error("Could not update load distribution");
    },
  });

  const reorderMutation = useMutation({
    mutationFn: async (nextRows: CodingCredentialSummary[]) => {
      const visit = getActiveOrgSelectionVersion();
      if (!organization || !isCurrentWorkspace(organization.id, visit)) throw new Error(WORKSPACE_CHANGED_MESSAGE);
      await api.codingCredentials.reorder("org", nextRows.map((row) => row.id));
      const nextDefault = defaultCredential(nextRows);
      if (!nextDefault || defaultAgent === nextDefault.agent) return;
      if (isCurrentWorkspace(organization.id, visit)) {
        try {
          await api.settings.update({ settings: { default_agent_type: nextDefault.agent } });
          return;
        } catch (error) {
          captureError(error, { feature: "coding-auth-default-agent" });
        }
      }
      toast.warning("Credential order saved", {
        description: "Could not confirm the default agent. Open the preferred credential in its workspace and choose Set as default to retry.",
      });
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.codingCredentials.all });
      void queryClient.invalidateQueries({ queryKey: queryKeys.settings.all });
    },
    onError: (error) => {
      captureError(error, { feature: "coding-auth-reorder" });
      toast.error("Could not update fallback order");
    },
  });

  const stackCreateMutation = useMutation({
    mutationFn: async (defaultVisit: number | null) => {
      if (defaultVisit !== null && (!organization || !isCurrentWorkspace(organization.id, defaultVisit))) {
        throw new Error(WORKSPACE_CHANGED_MESSAGE);
      }
      const nextLabel = label.trim() || (
        provider === "opencode"
          ? openCodeCredentialLabel(effectiveOpenCodeBackingProvider)
          : defaultLabel(provider, authType)
      );
      // The unified create endpoint returns the new row unwrapped (no
      // SingleResponse envelope).
      return api.codingCredentials.create({
        scope: "org",
        agent: provider,
        auth_type: "api_key",
        label: nextLabel,
        api_key: apiKey,
        ...(provider === "opencode" ? { api_type: effectiveOpenCodeBackingProvider } : {}),
        ...(provider === "amp"
          ? { agent_defaults: { AMP_MODE: ampMode } }
          : provider === "pi"
            ? { agent_defaults: { PI_MODEL: piModel } }
            : provider === "opencode"
              ? { agent_defaults: openCodeAgentDefaults(effectiveOpenCodeModel, openCodeCustomModel) }
            : {}),
      });
    },
    onSuccess: async (created, defaultVisit) => {
      await queryClient.invalidateQueries({ queryKey: queryKeys.codingCredentials.all });
      await queryClient.invalidateQueries({ queryKey: queryKeys.settings.all });
      closeAddModal();
      if (defaultVisit !== null) {
        if (!isCurrentWorkspace(created.org_id, defaultVisit)) {
          toast.warning("Credential added", {
            description: "The workspace changed before it could be made the default. Open the credential in its original workspace and choose Set as default.",
          });
          return;
        }
        const nextRows = moveRowToTop([created, ...rows], created.id);
        await reorderMutation.mutateAsync(nextRows);
      }
      toast.success("Auth added");
    },
    onError: (error) => {
      captureError(error, { feature: "coding-auth-create" });
      toast.error("Could not create auth");
    },
  });

  const renameMutation = useMutation({
    mutationFn: (nextLabel: string) => api.codingCredentials.update(selectedId ?? "", { scope: "org", label: nextLabel }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.codingCredentials.all });
      toast.success("Auth renamed");
    },
    onError: (error) => {
      captureError(error, { feature: "coding-auth-rename" });
      toast.error("Could not rename auth");
    },
  });

  const deleteMutation = useMutation({
    mutationFn: (id: string) => api.codingCredentials.delete(id, "org"),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.codingCredentials.all });
      setSelectedId(null);
      setRenameValue("");
      toast.success("Auth removed");
    },
    onError: (error) => {
      captureError(error, { feature: "coding-auth-delete" });
      toast.error("Could not remove auth");
    },
  });

  const selectedProvider = PROVIDER_OPTIONS.find((option) => option.key === provider) ?? PROVIDER_OPTIONS[0];
  const effectiveAuthType = selectedProvider.supportsSubscription ? authType : "api_key";
  const generatedLabel = label.trim() || (
    provider === "opencode"
      ? openCodeCredentialLabel(effectiveOpenCodeBackingProvider)
      : defaultLabel(provider, effectiveAuthType)
  );
  // Insertion point and "Set as default" only reorder stored priorities,
  // which a spread stack ignores until spreading is turned off again.
  const showInsertionSelect = Boolean(organization) && selectedProvider.supportsStackOrder && !spreadLoad;
  const showAuthTypeSelector = selectedProvider.supportsSubscription;
  const addBusy = stackCreateMutation.isPending;

  function closeAddModal() {
    setAddOpen(false);
    setLabel("");
    setApiKey("");
    setProvider("codex");
    setAuthType("subscription");
    setInsertionMode("next_fallback");
    setAmpMode(AVAILABLE_AMP_MODES[0] ?? "smart");
    setPiModel(PI_MODEL_CLAUDE_OPUS_48);
    setOpenCodeBackingProvider(DEFAULT_OPENCODE_BACKING_PROVIDER);
    setOpenCodeBackingProviderTouched(false);
    setOpenCodeModel(openCodeDefaultModelForBackingProvider(DEFAULT_OPENCODE_BACKING_PROVIDER));
    setOpenCodeModelTouched(false);
    setOpenCodeCustomModel("");
  }

  function updateOpenCodeBackingProvider(value: OpenCodeBackingProvider, touched = true) {
    if (touched) setOpenCodeBackingProviderTouched(true);
    setOpenCodeBackingProvider(value);
    setOpenCodeModel(openCodeDefaultModelForBackingProvider(value));
    setOpenCodeModelTouched(false);
    setOpenCodeCustomModel("");
  }

  function updateOpenCodeModel(value: string) {
    setOpenCodeModelTouched(true);
    setOpenCodeModel(value);
  }

  function updateApiKey(next: string) {
    setApiKey(next);
  }

  function openAddModal(nextProvider: ModalProvider) {
    setProvider(nextProvider);
    setAuthType(PROVIDER_OPTIONS.find((option) => option.key === nextProvider)?.supportsSubscription ? "subscription" : "api_key");
    setAddOpen(true);
  }

  function handleContinueAdd() {
    if (effectiveAuthType === "subscription") {
      if (provider === "codex") {
        setShowCodexModal(true);
        setAddOpen(false);
        return;
      }
      if (provider === "claude_code") {
        setShowClaudeModal(true);
        setAddOpen(false);
        return;
      }
    }
    stackCreateMutation.mutate(showInsertionSelect && insertionMode === "make_default" ? getActiveOrgSelectionVersion() : null);
  }

  if (!isAdmin) {
    return (
      <PageContainer>
        <div className="space-y-6 pt-2">
          <PageHeader
            title="Coding agents"
            description="View the org's coding-agent auth stack. Only admins can change shared auths."
          />
          <div className="rounded-md bg-muted px-3 py-2 text-xs text-muted-foreground">
            <ShieldAlert className="mr-1.5 inline h-3.5 w-3.5 align-text-bottom" />
            Read-only view. Only admins can add, edit, or reorder coding auths.
          </div>
          <section className="space-y-3">
            <OrgAuthsHeader spreadLoad={spreadLoad} />
            {rows.length === 0 ? (
              <Card>
                <EmptyState
                  variant="inline"
                  icon={KeyRound}
                  title="No org coding auths yet"
                  description="Ask an admin to add org-level auths so coding-agent sessions have shared fallback credentials."
                />
              </Card>
            ) : (
              <Card>
                <CardContent className="p-0">
                  <div className="divide-y divide-border/50">
                    {rows.map((row, index) => (
                      <div
                        key={row.id}
                        className="grid gap-2 px-4 py-3 md:grid-cols-[60px_minmax(0,1fr)_minmax(0,1fr)_140px] md:items-center"
                      >
                        <div className="text-xs font-semibold text-muted-foreground">
                          #{index + 1}
                        </div>
                        <div className="text-xs font-medium">
                          {AGENTS_BY_KEY[row.agent]?.label ?? row.agent}
                        </div>
                        <div className="text-xs text-muted-foreground truncate">
                          {row.label}
                        </div>
                        <div>
                          <Badge variant="outline" className="text-xs">
                            {capitalizeWords(row.status)}
                          </Badge>
                        </div>
                      </div>
                    ))}
                  </div>
                </CardContent>
              </Card>
            )}
          </section>

          <section className="space-y-3">
            <h2 className="text-xs font-medium text-foreground">Default capabilities</h2>
            <Card>
              <CardContent className="divide-y divide-border/50 p-0">
                {capabilityCatalog.map((definition) => {
                  const grant = capabilityGrants.find((item) => item.capability_id === definition.id);
                  return (
                    <div key={definition.id} className="flex items-center justify-between gap-4 px-4 py-3">
                      <div className="min-w-0 space-y-1">
                        <div className="flex items-center gap-1.5">
                          <p className="text-sm font-medium text-foreground">{definition.display_name}</p>
                          <CapabilityInfoTooltip definition={definition} />
                        </div>
                        <p className="text-xs text-muted-foreground">{definition.description}</p>
                      </div>
                      <Switch checked={Boolean(grant?.enabled)} disabled aria-label={`${definition.display_name} default capability`} />
                    </div>
                  );
                })}
              </CardContent>
            </Card>
          </section>

          <SettingsLastActivity
            scopes={[{ resource_type: "credential" }, { resource_type: "settings" }]}
            title="Coding agent settings activity"
          />
        </div>
      </PageContainer>
    );
  }

  return (
    <PageContainer>
      <div className="space-y-8 pt-2">
        <PageHeader
          title="Coding agents"
          description="Control which auths the org can use and how fallback works."
          action={(
            <Button onClick={() => openAddModal("codex")}>
              <Plus className="mr-2 h-4 w-4" />
              Add auth
            </Button>
          )}
        />
        <section className="space-y-4">
          <OrgAuthsHeader showReorderHint={!spreadLoad} spreadLoad={spreadLoad} />
          <CodingAuthStack
            reorderDisabled={!organization}
            rows={rows}
            selectedId={selectedId}
            distribution={distribution}
            onDistributionChange={(next) => distributionMutation.mutate(next)}
            distributionPending={distributionMutation.isPending}
            onSelect={(id) => {
              setSelectedId(id);
              setRenameValue(rows.find((row) => row.id === id)?.label ?? "");
            }}
            onMove={(id, direction) => {
              const nextRows = moveRows(rows, id, direction);
              reorderMutation.mutate(nextRows);
            }}
            onReorder={(sourceId, targetId, position) => {
              const nextRows = reorderRows(rows, sourceId, targetId, position);
              if (nextRows === rows) return;
              reorderMutation.mutate(nextRows);
            }}
          />
        </section>

        <section className="space-y-4">
          <div className="space-y-1.5">
            <h2 className="text-xs font-medium text-foreground">Organization defaults</h2>
            <p className="text-xs text-muted-foreground">
              Applied to new manual sessions when a member has not saved a personal default. A session selection still takes precedence.
            </p>
          </div>
          <Card>
            <CardContent className="grid gap-6 p-4 sm:grid-cols-2">
              {([
                { agent: "codex" as const, label: "Codex", models: AVAILABLE_CODEX_MODELS },
                { agent: "claude_code" as const, label: "Claude Code", models: AVAILABLE_CLAUDE_CODE_MODELS },
              ]).map(({ agent, label, models }) => {
                const orgModel = getOrgDefaultCodingAgentModel(settings, agent);
                // A model that has since left the curated list is still stored and
                // still inert. Radix renders an unmatched value as the placeholder,
                // which would read as "nothing is set" — list it explicitly so the
                // stale setting is visible and clearable.
                const retiredModel = orgModel && !(models as readonly string[]).includes(orgModel) ? orgModel : "";
                return (
                <div key={agent} className="space-y-4">
                  <div className="space-y-2">
                    <Label htmlFor={`org-default-model-${agent}`}>{label} model</Label>
                    <Select
                      // Settings PATCHes are read/merge/whole-blob writes, so
                      // serialize these controls to prevent overlapping saves
                      // from discarding one another.
                      disabled={!organization || defaultsMutation.isPending}
                      // Patch only the edited key: the server deep-merges settings, so
                      // sending the whole map would let a second edit revert the first
                      // one it raced with off a stale cache.
                      value={orgModel || "__default__"}
                      onValueChange={(value) => defaultsMutation.mutate({
                        coding_agent_model_defaults: { [agent]: value === "__default__" ? "" : value },
                      })}
                    >
                      <SelectTrigger id={`org-default-model-${agent}`} aria-label={`Organization default ${label} model`}>
                        <SelectValue placeholder="Provider default" />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="__default__">Provider default</SelectItem>
                        {retiredModel ? <SelectItem value={retiredModel}>{retiredModel} (no longer available)</SelectItem> : null}
                        {models.map((model) => <SelectItem key={model} value={model}>{model}</SelectItem>)}
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-2">
                    <Label htmlFor={`org-default-reasoning-${agent}`}>{label} reasoning</Label>
                    <Select
                      disabled={!organization || defaultsMutation.isPending}
                      value={getOrgDefaultCodingAgentReasoning(settings, agent) || "__default__"}
                      onValueChange={(value) => defaultsMutation.mutate({
                        coding_agent_reasoning_defaults: { [agent]: value === "__default__" ? "" : toCodingAgentReasoningEffort(value) },
                      })}
                    >
                      <SelectTrigger id={`org-default-reasoning-${agent}`} aria-label={`Organization default ${label} reasoning`}>
                        <SelectValue placeholder="Agent default" />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="__default__">Agent default</SelectItem>
                        {CODING_AGENT_REASONING_OPTIONS_BY_AGENT[agent].options.map((option) => (
                          <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                </div>
                );
              })}
            </CardContent>
          </Card>
        </section>

        <section className="space-y-4">
          <div className="space-y-1.5">
            <h2 className="text-xs font-medium text-foreground">Default capabilities</h2>
            <p className="text-xs text-muted-foreground">
              Controls what future manual coding-agent sessions can inspect or do by default.
            </p>
          </div>
          <Card>
            <CardContent className="divide-y divide-border/50 p-0">
              {capabilityCatalog.map((definition) => {
                const grant = capabilityGrants.find((item) => item.capability_id === definition.id);
                const unavailable = definition.availability && !definition.availability.available;
                return (
                  <div key={definition.id} className="grid gap-3 px-4 py-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center">
                    <div className="min-w-0 space-y-1">
                      <div className="flex items-center gap-1.5">
                        <p className="text-sm font-medium text-foreground">{definition.display_name}</p>
                        <CapabilityInfoTooltip definition={definition} />
                      </div>
                      <p className="text-xs text-muted-foreground">{unavailable ? definition.availability?.reason : definition.description}</p>
                    </div>
                    <Switch
                      checked={Boolean(grant?.enabled)}
                      disabled={capabilityMutation.isPending || unavailable}
                      onCheckedChange={(checked) => setCapabilityEnabled(definition, checked)}
                      aria-label={`${definition.display_name} default capability`}
                    />
                  </div>
                );
              })}
            </CardContent>
          </Card>
        </section>

        <SettingsLastActivity
          scopes={[{ resource_type: "credential" }, { resource_type: "settings" }]}
          title="Coding agent settings activity"
        />

        <Sheet open={Boolean(selected)} onOpenChange={(open) => { if (!open) setSelectedId(null); }}>
          <SheetContent className="w-full sm:max-w-lg">
            {selected ? (
              <>
                <SheetHeader>
                  <div className="flex items-center gap-2">
                    <SheetTitle>{selected.label}</SheetTitle>
                    {selected.is_default && !spreadLoad ? <Badge>Default</Badge> : null}
                  </div>
                  <SheetDescription>
                    {selected.agent === "codex"
                      ? "Codex"
                      : selected.agent === "claude_code"
                        ? "Claude Code"
                        : selected.agent === "amp"
                          ? "Amp"
                          : selected.agent === "opencode"
                            ? "OpenCode"
                            : "Pi"} {selected.auth_type === "subscription" ? "subscription" : "API key"} auth
                  </SheetDescription>
                </SheetHeader>

                <div className="mt-6 space-y-6">
                  <div className="grid gap-3 text-sm">
                    <div className="flex items-center justify-between">
                      <span className="text-muted-foreground">Status</span>
                      <span className={authStatusTone(selected.status)}>{capitalizeWords(selected.status)}</span>
                    </div>
                    <div className="flex items-center justify-between">
                      <span className="text-muted-foreground">Priority</span>
                      <span>{selected.priority}</span>
                    </div>
                    <div className="flex items-center justify-between">
                      <span className="text-muted-foreground">Scope</span>
                      <span className="capitalize">{selected.scope}</span>
                    </div>
                    <div className="flex items-center justify-between gap-4">
                      <span className="text-muted-foreground">Usage note</span>
                      <span className="text-right">{selected.usage_note ? capitalizeWords(selected.usage_note) : "Unavailable"}</span>
                    </div>
                  </div>

                  <div className="space-y-2">
                    <Label htmlFor="rename-auth">Name</Label>
                    <Input id="rename-auth" value={renameValue} onChange={(event) => setRenameValue(event.target.value)} />
                  </div>

                  <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-between">
                    <div className="flex flex-wrap gap-2">
                      {!spreadLoad ? (
                        <Button
                          variant="outline"
                          onClick={() => {
                            if (selected.priority === 1) defaultsMutation.mutate({ default_agent_type: selected.agent });
                            else reorderMutation.mutate(moveRowToTop(rows, selected.id));
                          }}
                          disabled={!organization || reorderMutation.isPending || defaultsMutation.isPending || (selected.priority === 1 && !canRepairDefault)}
                        >
                          Set as default
                        </Button>
                      ) : null}
                      <Button
                        variant="ghost"
                        className="text-destructive hover:text-destructive"
                        onClick={() => deleteMutation.mutate(selected.id)}
                      >
                        <Trash2 className="mr-2 h-4 w-4" />
                        Remove
                      </Button>
                    </div>
                    <Button
                      onClick={() => renameMutation.mutate(renameValue.trim() || selected.label)}
                      disabled={
                        !renameValue.trim()
                        || renameValue.trim() === selected.label
                        || renameMutation.isPending
                      }
                    >
                      Save
                    </Button>
                  </div>
                </div>
              </>
            ) : null}
          </SheetContent>
        </Sheet>

        <CodingAuthDialog
          open={addOpen}
          onOpenChange={(open) => {
            if (!open) closeAddModal();
            else setAddOpen(true);
          }}
          title="Add auth"
          description="Add access for a coding agent."
          providerOptions={PROVIDER_OPTIONS}
          provider={provider}
          onProviderChange={(value) => {
            const nextProvider = value as ModalProvider;
            setProvider(nextProvider);
            if (!PROVIDER_OPTIONS.find((option) => option.key === nextProvider)?.supportsSubscription) {
              setAuthType("api_key");
            }
          }}
          primaryLabel={effectiveAuthType === "subscription" ? "Continue" : "Save auth"}
          onPrimary={handleContinueAdd}
          primaryDisabled={addBusy || (effectiveAuthType === "api_key" && !apiKey.trim())}
          onCancel={closeAddModal}
        >
          <>
            {showAuthTypeSelector ? (
              <div className="space-y-2">
                <Label>Auth type</Label>
                <RadioGroup
                  value={effectiveAuthType}
                  onValueChange={(value) => setAuthType(value as AddFlowAuthType)}
                  className="grid gap-3 md:grid-cols-2"
                >
                  <Label htmlFor="auth-subscription" className="flex cursor-pointer items-start gap-3 rounded-xl border border-border p-4">
                    <RadioGroupItem value="subscription" id="auth-subscription" />
                    <div className="space-y-1">
                      <div className="font-medium text-sm">Subscription</div>
                      <p className="text-xs text-muted-foreground">
                        Use this when a seat is already provisioned and you want managed sign-in.
                      </p>
                    </div>
                  </Label>
                  <Label htmlFor="auth-api-key" className="flex cursor-pointer items-start gap-3 rounded-xl border border-border p-4">
                    <RadioGroupItem value="api_key" id="auth-api-key" />
                    <div className="space-y-1">
                      <div className="font-medium text-sm">API key</div>
                      <p className="text-xs text-muted-foreground">
                        Use this for service accounts, rotation, and pay-as-you-go billing.
                      </p>
                    </div>
                  </Label>
                </RadioGroup>
              </div>
            ) : null}

            <div className="space-y-2">
              <Label htmlFor="auth-label">Name</Label>
              <Input
                id="auth-label"
                value={label}
                onChange={(event) => setLabel(event.target.value)}
                placeholder={`Optional — defaults to “${generatedLabel}”`}
              />
            </div>

            {effectiveAuthType === "api_key" ? (
              <>
                {provider === "amp" ? (
                  <div className="space-y-2">
                    <Label htmlFor="amp-mode">Default mode</Label>
                    <Select value={ampMode} onValueChange={setAmpMode}>
                      <SelectTrigger id="amp-mode">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        {AVAILABLE_AMP_MODES.map((mode) => (
                          <SelectItem key={mode} value={mode}>{capitalizeWords(mode)}</SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                ) : null}
                {provider === "pi" ? (
                  <div className="space-y-2">
                    <Label htmlFor="pi-model">Default model</Label>
                    <Select value={piModel} onValueChange={setPiModel}>
                      <SelectTrigger id="pi-model">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        {AVAILABLE_PI_MODELS.map((model) => (
                          <SelectItem key={model} value={model}>{model}</SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                ) : null}
                {provider === "opencode" ? (
                  <>
                    <div className="space-y-2">
                      <Label htmlFor="opencode-backing-provider">OpenCode provider</Label>
                      <Select value={effectiveOpenCodeBackingProvider} onValueChange={(value) => updateOpenCodeBackingProvider(value as OpenCodeBackingProvider)}>
                        <SelectTrigger id="opencode-backing-provider">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {OPENCODE_BACKING_PROVIDER_OPTIONS.map((option) => (
                            <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                      <p className="text-xs text-muted-foreground">{OPENCODE_US_INFERENCE_HELP_TEXT}</p>
                      {openCodeKeyDetection && apiKey.trim() ? (
                        <p className="text-xs text-muted-foreground">
                          {openCodeBackingProviderTouched
                            ? "Provider set manually. Change it if this key should use a different OpenCode route."
                            : openCodeKeyDetection.message}
                        </p>
                      ) : null}
                    </div>
                    <div className="space-y-2">
                      <Label htmlFor="opencode-model">Default model</Label>
                      <Select value={effectiveOpenCodeModel} onValueChange={updateOpenCodeModel}>
                        <SelectTrigger id="opencode-model">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {openCodeModelOptions.map((model) => (
                            <SelectItem key={model} value={model}>{model}</SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                    <OpenCodeCustomModelField
                      id="opencode-model-custom"
                      value={openCodeCustomModel}
                      onChange={setOpenCodeCustomModel}
                    />
                  </>
                ) : null}
                <div className="space-y-2">
                  <Label htmlFor="auth-api-key-input" className="flex items-center gap-2">
                    API key
                    <APIKeyHelpTooltip
                      ariaLabel={`Where to get a ${apiKeyHelp(provider).label} API key`}
                      description={apiKeyHelp(provider).description}
                      href={apiKeyHelp(provider).href}
                      linkLabel={apiKeyHelp(provider).linkLabel}
                    />
                  </Label>
                  <Input
                    id="auth-api-key-input"
                    type="password"
                    value={apiKey}
                    onChange={(event) => updateApiKey(event.target.value)}
                    placeholder={provider === "amp" ? "amp_..." : provider === "pi" ? "pi_..." : provider === "opencode" ? "OpenCode or provider key" : provider === "claude_code" ? "sk-ant-..." : "sk-..."}
                  />
                </div>
              </>
            ) : null}

            {showInsertionSelect ? (
              <div className="space-y-2">
                <Label htmlFor="insertion-mode">Insertion point</Label>
                <Select value={insertionMode} onValueChange={(value) => setInsertionMode(value as InsertionMode)}>
                  <SelectTrigger id="insertion-mode">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="next_fallback">Add as next fallback</SelectItem>
                    <SelectItem value="make_default">Make default</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            ) : null}
          </>
        </CodingAuthDialog>

        {showCodexModal ? (
          <CodexDeviceCodeModal
            label={generatedLabel}
            scope="org"
            onClose={() => {
              setShowCodexModal(false);
              closeAddModal();
            }}
            onConnected={() => {
              setShowCodexModal(false);
              closeAddModal();
              void queryClient.invalidateQueries({ queryKey: queryKeys.codingCredentials.all });
            }}
          />
        ) : null}

        {showClaudeModal ? (
          <ClaudeCodeAuthModal
            label={generatedLabel}
            scope="org"
            onClose={() => {
              setShowClaudeModal(false);
              closeAddModal();
            }}
            onConnected={() => {
              setShowClaudeModal(false);
              closeAddModal();
              void queryClient.invalidateQueries({ queryKey: queryKeys.codingCredentials.all });
            }}
          />
        ) : null}
      </div>
    </PageContainer>
  );
}

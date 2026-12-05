"use client";

import { useEffect, useState, useSyncExternalStore, type ReactNode } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ErrorNotice } from "@/components/ui/error-notice";
import { SectionGroup } from "@/components/section-group";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { DisabledTooltip } from "@/components/ui/disabled-tooltip";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import type { AgentModelGroup } from "@/lib/agents";
import { useCodeReviewDrafts } from "@/contexts/code-review-drafts";
import { getActiveOrgId, getActiveOrgSelectionVersion, isCurrentWorkspace } from "@/lib/active-org";
import { api, ApiError } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";
import {
  effectivePolicyValue, isPolicyFieldCustomized, policyDependencies, policyFieldGroups, policyFieldLabel, policyFields, policyValue, repositoryPolicyPatch, updatePolicyDraft,
  type PolicyAgentChoice, type RepositoryPolicyDraft,
} from "@/lib/repository-review-policy";
import type { CodeReviewDescriptionRequirement, CodeReviewPromptExamplesResponse, RepositoryPolicyRevision, RepositoryReviewPolicy } from "@/lib/types";
import { PolicyAgentEditor, PolicyLines, PolicyRequirementsEditor, PolicyReviewersEditor, PolicySelect, PolicyValueSummary, policyOutcomes } from "./repository-policy-fields";

type PolicyField = typeof policyFields[number];
type PreviewSelection = { expected: RepositoryPolicyRevision; versionID?: string };

function sameRevision(left: RepositoryPolicyRevision, right: RepositoryPolicyRevision) {
  return left.organization_version === right.organization_version && left.repository_version === right.repository_version;
}

function policyErrorField(error: Error | null | undefined): string | null {
  return error instanceof ApiError && error.details && typeof error.details === "object" && "field" in error.details
    ? String(error.details.field) : null;
}

function unavailableSetting(field: PolicyField, policy: RepositoryReviewPolicy) {
  const capabilities = policy.capabilities;
  if (field.key.startsWith("scheduling_policy.")) return capabilities.scheduling !== true;
  if (field.key === "continuation_policy.enabled") return capabilities.conditional_recheck !== true;
  if (field.key === "continuation_policy.automatic_evidence_rechecks") return capabilities.automatic_evidence_recheck !== true;
  return false;
}

function PolicySettingInput({ field, value, unavailable, groups, examples, recommendedPrompt, onChange }: {
  field: PolicyField;
  value: unknown;
  unavailable: boolean;
  groups: AgentModelGroup[];
  examples?: CodeReviewPromptExamplesResponse;
  recommendedPrompt: string;
  onChange: (value: unknown, source?: "manual" | "example") => void;
}) {
  switch (field.kind) {
    case "boolean":
      return <div className="flex items-center gap-2">
        <Switch aria-label={field.label} checked={Boolean(value)} onCheckedChange={onChange} disabled={unavailable && !value} />
        <PolicyValueSummary value={Boolean(value)} />
      </div>;
    case "number":
      return <Input className="max-w-40" aria-label={field.label} type="number" min={field.key === "agent_roster.reviewer_count" ? 1 : 0} step={1} disabled={unavailable}
        value={(value as number | undefined) ?? ""} onChange={(event) => onChange(event.target.value === "" ? undefined : event.target.valueAsNumber)} />;
    case "outcome":
      return <PolicySelect label={field.label} value={value as string} options={policyOutcomes} onChange={onChange} />;
    case "prompt": {
      const approval = field.key === "automated_approval_policy";
      const options = approval
        ? [{ value: recommendedPrompt, label: "Recommended prompt" }, ...(examples?.automated_approval_policies ?? []).map((example) => ({ value: example.policy, label: example.title }))]
        : (examples?.review_instructions ?? []).map((example) => ({ value: example.instructions, label: example.title }));
      const choices = options.map((option, index) => ({ value: String(index), label: option.label }));
      return <div className="space-y-2">
        <Textarea aria-label={field.label} value={String(value ?? "")} rows={5} onChange={(event) => onChange(event.target.value, "manual")} />
        {choices.length ? <PolicySelect label={`Use an example for ${field.label}`} value="" options={[{ value: "example", label: "Use an example" }, ...choices]}
          onChange={(selected) => {
            const option = options[Number(selected)];
            if (option) onChange(option.value, "example");
          }} /> : null}
      </div>;
    }
    case "list":
      return <PolicyLines label={field.label} items={value as string[]} onChange={onChange} />;
    case "requirements":
      return <PolicyRequirementsEditor items={value as CodeReviewDescriptionRequirement[]} onChange={onChange} />;
    case "reviewers":
      return <PolicyReviewersEditor choices={value as PolicyAgentChoice[]} groups={groups} onChange={onChange} />;
    case "orchestrator":
      return <PolicyAgentEditor label={field.label} choice={value as PolicyAgentChoice} groups={groups} defaultModel onChange={onChange} />;
  }
}

export function RepositoryPolicyEditor({ repositoryID, repositoryName, organizationID, canManage, draftScope, onOrganizationHistory, examples, recommendedPrompt, groups, connection }: {
  repositoryID: string;
  repositoryName: string;
  organizationID: string;
  canManage: boolean;
  draftScope: string;
  onOrganizationHistory: () => void;
  examples?: CodeReviewPromptExamplesResponse;
  recommendedPrompt: string;
  groups: AgentModelGroup[];
  connection: ReactNode;
}) {
  const drafts = useCodeReviewDrafts();
  const draft = useSyncExternalStore(drafts.repository.subscribe, () => drafts.repository.read(draftScope), () => undefined);
  const onDraftChange = (next: Parameters<typeof drafts.repository.change>[1]) => {
    // A save from a previous visit owns this draft until its response arrives.
    if (drafts.repository.read(draftScope)?.pending) return false;
    drafts.repository.change(draftScope, next);
    return true;
  };
  const queryClient = useQueryClient();
  const key = queryKeys.codeReviews.repositoryPolicy(repositoryID);
  const repositoryPolicy = useQuery({ queryKey: key, queryFn: () => api.codeReviews.getRepositoryPolicy(repositoryID) });
  const [waitingForPreviousSave, setWaitingForPreviousSave] = useState(() => Boolean(draft?.pending));
  useEffect(() => {
    if (!waitingForPreviousSave || draft?.pending) return;
    const visit = getActiveOrgSelectionVersion();
    let mounted = true;
    const isCurrent = () => mounted && drafts.isActive() && isCurrentWorkspace(organizationID, visit);
    const refresh = async () => {
      const policy = { queryKey: queryKeys.codeReviews.repositoryPolicy(repositoryID), exact: true };
      const history = { queryKey: queryKeys.codeReviews.repositoryPolicyHistory(repositoryID) };
      // The previous visit settled its own cache. Replace reads that this visit
      // may have started before the server committed the repository change.
      await Promise.all([queryClient.cancelQueries(policy), queryClient.cancelQueries(history)]);
      if (!isCurrent()) return;
      void queryClient.invalidateQueries(history);
      await queryClient.invalidateQueries(policy);
      if (isCurrent()) setWaitingForPreviousSave(false);
    };
    void refresh();
    return () => { mounted = false; };
  }, [draft?.pending, drafts, organizationID, queryClient, repositoryID, waitingForPreviousSave]);

  const policy = repositoryPolicy.data?.data;
  const loaded = Boolean(policy);
  useEffect(() => {
    if (!loaded) return;
    const revealLimitSetting = () => {
      const hash = window.location.hash.slice(1);
      const id = hash === "policy-max-lines-changed" ? "policy-max-additions" : hash;
      if (["policy-max-files-changed", "policy-max-additions", "policy-max-deletions"].includes(id)) {
        document.getElementById(id)?.scrollIntoView?.({ block: "center" });
      }
    };
    revealLimitSetting();
    window.addEventListener("hashchange", revealLimitSetting);
    return () => window.removeEventListener("hashchange", revealLimitSetting);
  }, [loaded]);
  const writable = canManage && policy?.capabilities.repository_policy_writes === true;
  const [previewSelection, setPreviewSelection] = useState<PreviewSelection>();
  const preview = useQuery({
    queryKey: [...key, "preview", previewSelection],
    queryFn: () => api.codeReviews.applyRepositoryPolicyRevision(repositoryID, previewSelection!.expected, previewSelection!.versionID, true),
    enabled: Boolean(previewSelection) && writable,
    retry: false,
    staleTime: 0,
  });
  const save = useMutation({
    mutationFn: (request: { patch: RepositoryPolicyDraft } | PreviewSelection) => {
      const activeOrganization = getActiveOrgId();
      if (!drafts.isActive() || !activeOrganization || activeOrganization !== organizationID) {
        throw new ApiError("CODE_REVIEW_POLICY_VERSION_CONFLICT", "Switch back to the organization to save this draft.");
      }
      return "patch" in request
        ? api.codeReviews.patchRepositoryPolicy(repositoryID, repositoryPolicyPatch(request.patch))
        : api.codeReviews.applyRepositoryPolicyRevision(repositoryID, request.expected, request.versionID);
    },
    onSuccess: (result) => {
      queryClient.setQueryData(key, result);
      void queryClient.invalidateQueries({ queryKey: key, exact: true });
      void queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.repositoryPolicyHistory(repositoryID) });
      void queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.policy });
      void queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.lists() });
      void queryClient.invalidateQueries({ queryKey: ["audit-logs"] });
      drafts.repository.change(draftScope, undefined);
      setPreviewSelection(undefined);
    },
    onError: (error, request) => {
      drafts.repository.change(draftScope, { patch: "patch" in request ? request.patch : undefined, error });
      setPreviewSelection(undefined);
      void queryClient.invalidateQueries({ queryKey: key, exact: true });
    },
  });
  if (repositoryPolicy.isPending) return <p role="status" className="text-sm text-muted-foreground">Loading repository policy…</p>;
  if (repositoryPolicy.isError || !policy) return <ErrorNotice title="Repository policy could not be loaded" description={repositoryPolicy.error?.message}
    action={{ label: "Retry", onClick: () => void repositoryPolicy.refetch() }} />;

  const pending = Boolean(draft?.pending) || save.isPending || waitingForPreviousSave;
  const patch = writable ? draft?.patch : undefined;
  const changedKeys = [...Object.keys(patch?.set ?? {}), ...(patch?.inherit ?? [])];
  const changed = changedKeys.length > 0;
  const stale = patch && !sameRevision(patch.expected_revision, policy.revision);
  const dependencies = policyDependencies(policy, patch);
  const invalidNumber = policyFields.some((field) => field.kind === "number" && patch && Object.hasOwn(patch.set, field.key)
    && !Number.isInteger(patch.set[field.key]));
  const unavailableActivations = policyFields.filter((field) => {
    if (!patch || !Object.hasOwn(patch.set, field.key) || !unavailableSetting(field, policy)) return false;
    const value = patch.set[field.key];
    const unchangedPin = (policy.overridden_keys ?? []).includes(field.key) && Object.is(policyValue(policy.config, field), value);
    return !unchangedPin && (field.kind === "number" || value === true);
  });
  const reviewerCount = patch?.set["agent_roster.reviewer_count"];
  const invalidReviewerCount = typeof reviewerCount === "number" && reviewerCount < 1;
  const blocked = dependencies.reduceCount || dependencies.reduceQuorum || dependencies.missingGuidance || invalidNumber || invalidReviewerCount || unavailableActivations.length > 0;
  const count = policy.overridden_keys?.length ?? 0;
  const change = (field: PolicyField, operation: Parameters<typeof updatePolicyDraft>[3]) => {
    const next = updatePolicyDraft(policy, patch, field.key, operation);
    onDraftChange(next ? { patch: next } : undefined);
  };
  const submit = (request: { patch: RepositoryPolicyDraft } | PreviewSelection) => {
    if (onDraftChange({ patch, pending: true })) save.mutate(request);
  };
  const suggestRoster = () => {
    const countKey = "agent_roster.reviewer_count";
    const quorumKey = "agent_roster.require_reviewer_quorum";
    const next = dependencies.reduceCount ? updatePolicyDraft(policy, patch, countKey, { type: "set", value: dependencies.count }) : patch;
    onDraftChange({ patch: dependencies.reduceQuorum
      ? updatePolicyDraft(policy, next, quorumKey, { type: "set", value: dependencies.count })
      : next });
  };
  const previewStale = previewSelection && !sameRevision(previewSelection.expected, policy.revision);
  const cannotConfirm = !previewSelection || !preview.data || preview.isError || previewStale || pending || !writable;
  const pinnedKeys = new Set(policy.overridden_keys ?? []);
  const newSettings = Object.keys(patch?.set ?? {}).filter((key) => !pinnedKeys.has(key)).map(policyFieldLabel);
  const updatedSettings = Object.keys(patch?.set ?? {}).filter((key) => pinnedKeys.has(key)).map(policyFieldLabel);
  const approvalGuidance = policyFields.find((field) => field.key === "automated_approval_policy")!;
  const focusGuidance = () => {
    if (!patch || !Object.hasOwn(patch.set, approvalGuidance.key)) {
      change(approvalGuidance, { type: "set", value: effectivePolicyValue(policy, patch, approvalGuidance) });
    }
    window.requestAnimationFrame(() => {
      document.getElementById("repository-policy-approval-guidance")?.querySelector("textarea")?.focus();
    });
  };
  const invalidField = policyErrorField(draft?.error);
  const previewUnavailableField = preview.error instanceof ApiError && preview.error.code === "CODE_REVIEW_CAPABILITY_UNAVAILABLE"
    ? policyErrorField(preview.error) : null;

  return <SectionGroup title={repositoryName} description={policy.effective_policy_version == null
    ? "Uses built-in policy defaults."
    : `Effective ${count ? "repository" : "organization"} policy · Version ${policy.effective_policy_version}`}
    action={<Badge variant="outline">{count} customized</Badge>} className="space-y-6">
    {!writable ? <p className="text-sm text-muted-foreground">{canManage ? "Repository policy editing is unavailable on this installation." : "An organization administrator can edit this policy."}</p> : null}
    {draft?.error ? <ErrorNotice title="Repository policy change could not be saved" description={invalidField
      ? `${policyFieldLabel(invalidField)}. ${draft.error.message}`
      : draft.error.message} /> : null}
    {stale && !pending ? <ErrorNotice title="The policy changed while you were editing" description="Review the current values and your draft before applying your changes."
      action={{ label: "Keep draft on current revision", onClick: () => onDraftChange({ patch: { ...patch, expected_revision: policy.revision } }) }} /> : null}
    <div className="flex flex-wrap gap-2">
      {count === 0 && canManage ? <Button type="button" variant="outline" size="sm" onClick={onOrganizationHistory}>Organization history</Button> : null}
      {writable && count > 0 ? <DisabledTooltip disabled={pending || changed} content={pending ? "Wait for the save to finish." : "Save or discard your draft first."}>
        <Button type="button" size="sm" variant="outline" disabled={pending || changed} onClick={() => setPreviewSelection({ expected: policy.revision })}>Reset repository policy</Button>
      </DisabledTooltip> : null}
    </div>
    {connection}
    {policyFieldGroups.map((group) => <SectionGroup key={group.title} title={group.title} variant="bordered" headingLevel={3}>
      <div className="divide-y divide-border">
        {group.fields.map((field) => {
          const customized = isPolicyFieldCustomized(policy, patch, field.key);
          const editing = Boolean(patch && Object.hasOwn(patch.set, field.key));
          const unavailable = unavailableSetting(field, policy);
          const value = effectivePolicyValue(policy, patch, field);
          const unavailableTiming = unavailable && field.kind === "number";
          const anchor = field.key === approvalGuidance.key ? "repository-policy-approval-guidance"
            : field.key.startsWith("risk_policy.max_") ? `policy-${field.key.split(".")[1].replaceAll("_", "-")}` : undefined;
          return <div key={field.key} id={anchor} className="scroll-mt-24 space-y-2 px-4 py-3.5">
            <div className="flex flex-wrap items-start justify-between gap-2">
              <div>
                <p className="font-medium">{field.label}</p>
                <p className="text-xs text-muted-foreground">{customized ? "Customized for this repository" : "Inherited from organization"}{changedKeys.includes(field.key) ? " · Draft" : ""}</p>
              </div>
              {writable ? <div className="flex flex-wrap gap-2">
                {customized ? <DisabledTooltip disabled={pending} content="Wait for the save to finish.">
                  <Button type="button" variant="outline" size="sm" disabled={pending} aria-label={`Use organization value for ${field.label}`}
                    onClick={() => change(field, { type: "inherit" })}>Use organization value</Button>
                </DisabledTooltip> : null}
                {!editing ? <DisabledTooltip disabled={pending || unavailableTiming} content={pending ? "Wait for the save to finish." : "Enable scheduling on this installation to edit timing settings."}>
                  <Button type="button" variant="outline" size="sm" disabled={pending || unavailableTiming} aria-label={`${customized ? "Edit" : "Customize"} ${field.label}`}
                    onClick={() => change(field, { type: "set", value })}>{customized ? "Edit" : "Customize"}</Button>
                </DisabledTooltip> : null}
              </div> : null}
            </div>
            {["list", "reviewers", "requirements"].includes(field.kind) && !customized && writable ? <p className="text-xs text-muted-foreground">Customizing replaces the full inherited list.</p> : null}
            {unavailable ? <p className="text-xs text-muted-foreground">Unavailable on this installation.</p> : null}
            {editing && writable && !pending ? <PolicySettingInput field={field} value={value} groups={groups} examples={examples} recommendedPrompt={recommendedPrompt} unavailable={unavailable}
              onChange={(value, source) => change(field, { type: "set", value, source })} /> : <div className="text-sm"><PolicyValueSummary value={value} /></div>}
            {stale && changedKeys.includes(field.key) ? <div className="text-sm text-muted-foreground">Current saved value <PolicyValueSummary value={policyValue(policy.config, field)} /></div> : null}
          </div>;
        })}
      </div>
    </SectionGroup>)}
    {changed ? <div className="sticky bottom-0 z-10 space-y-2 border border-border bg-card p-4">
      {newSettings.length > 0 ? <p className="text-sm">Customize {newSettings.join(", ")}.</p> : null}
      {updatedSettings.length > 0 ? <p className="text-sm">Update {updatedSettings.join(", ")}.</p> : null}
      {patch?.inherit.length ? <p className="text-sm">Return to organization values for {patch.inherit.map(policyFieldLabel).join(", ")}.</p> : null}
      {dependencies.missingGuidance ? <div className="space-y-2">
        <p className="text-sm text-destructive">Approval requires auto-approval guidance.</p>
        <div className="flex flex-wrap gap-2">
          <Button type="button" size="sm" variant="outline" disabled={pending} onClick={focusGuidance}>Edit approval guidance</Button>
          {policy.organization_config.automated_approval_policy.trim() ? <Button type="button" size="sm" variant="outline" disabled={pending}
            onClick={() => change(approvalGuidance, { type: "inherit" })}>Use organization guidance</Button> : null}
        </div>
      </div> : null}
      {!invalidReviewerCount && (dependencies.reduceCount || dependencies.reduceQuorum) ? <div className="space-y-2">
        <p className="text-sm">The panel can support {dependencies.count} reviewers. {dependencies.reduceCount ? "Reduce the reviewer count. " : ""}{dependencies.reduceQuorum ? "Reduce the quorum." : ""}</p>
        <Button type="button" variant="outline" size="sm" disabled={pending} onClick={suggestRoster}>Add required reviewer settings to this save</Button>
      </div> : null}
      {invalidNumber ? <p className="text-sm text-destructive">Enter a whole number for each customized limit.</p> : null}
      {invalidReviewerCount ? <p className="text-sm text-destructive">Reviewer count must be at least 1.</p> : null}
      {unavailableActivations.length ? <p className="text-sm text-destructive">Turn off or inherit unavailable settings before saving. {unavailableActivations.map((field) => field.label).join(", ")}.</p> : null}
      <div className="flex gap-2">
        <DisabledTooltip disabled={!writable || pending || Boolean(stale) || blocked} content={pending ? "Wait for the save to finish." : "Resolve the draft issues before saving."}>
          <Button type="button" disabled={!writable || pending || Boolean(stale) || blocked} onClick={() => patch && submit({ patch })}>{pending ? "Saving…" : "Save repository changes"}</Button>
        </DisabledTooltip>
        <DisabledTooltip disabled={pending} content="Wait for the save to finish."><Button type="button" variant="outline" disabled={pending} onClick={() => onDraftChange(undefined)}>Discard draft</Button></DisabledTooltip>
      </div>
    </div> : null}
    {canManage && policy.revision.repository_version > 0 ? <RepositoryPolicyHistory repositoryID={repositoryID} writable={writable && !pending && !changed}
      onRestore={(versionID) => setPreviewSelection({ expected: policy.revision, versionID })} /> : null}
    <Dialog open={Boolean(previewSelection)} onOpenChange={(open) => { if (!open && !pending) setPreviewSelection(undefined); }}>
      <DialogContent className="max-h-[85vh] overflow-auto sm:max-w-xl">
        <DialogHeader>
          <DialogTitle>{previewSelection?.versionID ? "Restore override choices" : "Reset repository policy"}</DialogTitle>
          <DialogDescription>{repositoryName} will use these effective values after applying today’s organization defaults.</DialogDescription>
        </DialogHeader>
        {preview.isPending ? <p role="status">Loading preview…</p> : preview.isError ? <ErrorNotice title="Policy preview could not be loaded" description={previewUnavailableField ? `${policyFieldLabel(previewUnavailableField)} is unavailable on this installation.` : preview.error.message}
          action={previewUnavailableField ? undefined : preview.error instanceof ApiError && preview.error.code === "CODE_REVIEW_POLICY_VERSION_CONFLICT"
            ? { label: "Reload current policy", onClick: () => { setPreviewSelection(undefined); void repositoryPolicy.refetch(); } }
            : { label: "Retry preview", onClick: () => void preview.refetch() }} /> : null}
        {previewStale ? <ErrorNotice title="The policy changed after this preview" description="Close and reopen the preview to review the latest values." /> : null}
        {preview.data?.data && !previewStale ? <PolicyChanges before={policy} after={preview.data.data} /> : null}
        <DialogFooter>
          <DisabledTooltip disabled={pending} content="Wait for the save to finish."><Button type="button" variant="outline" disabled={pending} onClick={() => setPreviewSelection(undefined)}>Cancel</Button></DisabledTooltip>
          <DisabledTooltip disabled={cannotConfirm} content="A current preview is required.">
            <Button type="button" disabled={cannotConfirm}
              onClick={() => previewSelection && submit(previewSelection)}>{previewSelection?.versionID ? "Restore policy" : "Reset policy"}</Button>
          </DisabledTooltip>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </SectionGroup>;
}

function PolicyChanges({ before, after }: { before: RepositoryReviewPolicy; after: RepositoryReviewPolicy }) {
  const changes = policyFields.flatMap((field) => {
    const oldValue = policyValue(before.config, field);
    const newValue = policyValue(after.config, field);
    const oldOwner = isPolicyFieldCustomized(before, undefined, field.key);
    const newOwner = isPolicyFieldCustomized(after, undefined, field.key);
    if (JSON.stringify(oldValue) === JSON.stringify(newValue) && oldOwner === newOwner && field.key !== "approval_mode") return [];
    return [{ field, oldValue, newValue, oldOwner, newOwner }];
  });
  return <div className="divide-y divide-border">
    {changes.map(({ field, oldValue, newValue, oldOwner, newOwner }) => <div className="space-y-2 py-3" key={field.key}>
      <p className="font-medium">{field.label}</p>
      <div className="grid gap-2 text-sm sm:grid-cols-2">
        <div><p className="text-muted-foreground">Current · {oldOwner ? "Customized" : "Inherited"}</p><PolicyValueSummary value={oldValue} /></div>
        <div><p className="text-muted-foreground">After · {newOwner ? "Customized" : "Inherited"}</p><PolicyValueSummary value={newValue} />
          {unavailableSetting(field, after) ? <p className="text-muted-foreground">Unavailable on this installation.</p> : null}
        </div>
      </div>
    </div>)}
  </div>;
}

const revisionLabels = { edit: "Repository edit", restore: "Restored override choices", reset: "Reset to organization defaults", organization_update: "Organization update" };

function RepositoryPolicyHistory({ repositoryID, writable, onRestore }: { repositoryID: string; writable: boolean; onRestore: (id: string) => void }) {
  const [newer, setNewer] = useState("");
  const [older, setOlder] = useState("");
  const history = useInfiniteQuery({
    queryKey: queryKeys.codeReviews.repositoryPolicyHistory(repositoryID),
    queryFn: ({ pageParam }) => api.codeReviews.listRepositoryPolicyVersions(repositoryID, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (lastPage) => lastPage.meta?.next_cursor || undefined,
  });
  const rows = history.data?.pages.flatMap((page) => page.data) ?? [];
  const comparison = useQuery({
    queryKey: queryKeys.codeReviews.repositoryPolicyComparison(repositoryID, newer, older),
    queryFn: () => api.codeReviews.compareRepositoryPolicyVersions(repositoryID, newer, older),
    enabled: Boolean(newer && older && newer !== older),
  });
  const options = rows.map((row) => ({ value: row.id, label: `Version ${row.version}` }));
  const newerVersion = rows.find((row) => row.id === newer)?.version;
  const olderOptions = options.filter((option) => rows.some((row) => row.id === option.value && row.version < (newerVersion ?? 0)));
  const selectNewer = (id: string) => {
    setNewer(id);
    const version = rows.find((row) => row.id === id)?.version ?? 0;
    if (!rows.some((row) => row.id === older && row.version < version)) setOlder("");
  };
  return <SectionGroup title="Repository history" variant="bordered" headingLevel={3}>
    {history.isPending ? <p role="status">Loading history…</p> : null}
    {history.isError ? <ErrorNotice title="Repository history could not be loaded" action={{ label: "Retry", onClick: () => void history.refetch() }} /> : null}
    <div className="divide-y divide-border">
      {rows.map((row) => <div className="flex flex-wrap items-center justify-between gap-2 px-4 py-3.5" key={row.id}>
        <div>
          <p className="font-medium">Version {row.version} · {revisionLabels[row.repository_change_kind]}</p>
          <p className="text-xs text-muted-foreground">Organization version {row.base_org_version} · {new Date(row.created_at).toLocaleString()}</p>
          <p className="text-sm">{row.changed_keys?.map(policyFieldLabel).join(", ")}</p>
        </div>
        <DisabledTooltip disabled={!writable} content="Enable repository editing and save or discard any draft first.">
          <Button type="button" variant="outline" size="sm" disabled={!writable} onClick={() => onRestore(row.id)} aria-label={`Preview restoration of version ${row.version}`}>Preview restore</Button>
        </DisabledTooltip>
      </div>)}
    </div>
    {history.hasNextPage ? <DisabledTooltip disabled={history.isFetchingNextPage} content="Loading more versions."><Button type="button" variant="outline" size="sm" disabled={history.isFetchingNextPage} onClick={() => void history.fetchNextPage()}>Load more versions</Button></DisabledTooltip> : null}
    {options.length > 1 ? <div className="grid gap-2 sm:grid-cols-2">
      <PolicySelect label="Newer repository version" value={newer} onChange={selectNewer} options={options.slice(0, -1)} />
      {newer ? <PolicySelect label="Older repository version" value={older} onChange={setOlder} options={olderOptions} /> : null}
    </div> : null}
    {comparison.isError ? <ErrorNotice title="Repository versions could not be compared" description={comparison.error.message} /> : null}
    {comparison.data?.data.changes.length === 0 ? <p className="text-sm text-muted-foreground">These versions have the same values and inheritance.</p> : null}
    {comparison.data?.data.changes.map((change) => <div key={change.path} className="space-y-2 border-t border-border py-3">
      <p className="font-medium">{policyFieldLabel(change.path)}</p>
      <div className="grid gap-2 text-sm sm:grid-cols-2">
        <div><p className="text-muted-foreground">Before · {change.before_overridden ? "Customized" : "Inherited"}</p><PolicyValueSummary value={change.before} /></div>
        <div><p className="text-muted-foreground">After · {change.after_overridden ? "Customized" : "Inherited"}</p><PolicyValueSummary value={change.after} /></div>
      </div>
    </div>)}
  </SectionGroup>;
}

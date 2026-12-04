"use client";

import { createContext, useContext, useLayoutEffect, useState } from "react";
import type { ApiError } from "@/lib/api";
import { coalesceCodeReviewPolicy, overlappingPolicyFields, policyDraftFromFields, policyFieldEdits, retryPolicyDraft, savedPolicyFields, type PolicyFieldEdit } from "@/lib/code-review-autosave";
import type { RepositoryPolicyDraftState } from "@/lib/repository-review-policy";
import type { CodeReviewPolicyConfig, CodeReviewPolicyEditSource } from "@/lib/types";

type OrganizationPolicyDraft = { error: ApiError; draft: CodeReviewPolicyConfig };

function createPolicyDraftStore<Draft>() {
  const drafts = new Map<string, Draft>();
  const listeners = new Set<() => void>();
  return {
    read: (scope: string) => drafts.get(scope),
    change: (scope: string, draft: Draft | undefined) => {
      if (draft) drafts.set(scope, draft);
      else drafts.delete(scope);
      for (const notify of listeners) notify();
    },
    subscribe: (notify: () => void) => {
      listeners.add(notify);
      return () => { listeners.delete(notify); };
    },
  };
}

function createCodeReviewDraftSession() {
  let active = false;
  const organizationByConfig = new WeakMap<CodeReviewPolicyConfig, string>();
  const sourceByConfig = new WeakMap<CodeReviewPolicyConfig, CodeReviewPolicyEditSource>();
  const organization = createPolicyDraftStore<OrganizationPolicyDraft>();
  const pendingRetries = createPolicyDraftStore<true>();
  const retryOwners = new WeakMap<CodeReviewPolicyConfig, string>();
  const finishRetry = (draft: CodeReviewPolicyConfig) => {
    const owner = retryOwners.get(draft);
    if (owner) pendingRetries.change(owner, undefined);
  };
  type FieldResult = Pick<PolicyFieldEdit, "path" | "order"> & {
    failure?: { value: unknown; error: ApiError; source?: CodeReviewPolicyEditSource };
  };
  const resultsByOrg = new Map<string, Map<string, FieldResult>>();
  const discardOrganization = (org: string) => {
    if (pendingRetries.read(org)) return;
    for (const result of resultsByOrg.get(org)?.values() ?? []) delete result.failure;
    organization.change(org, undefined);
  };
  const session = {
    repository: createPolicyDraftStore<RepositoryPolicyDraftState>(),
    organization,
    pendingRetries,
    finishRetry,
    settleOrganization: (org: string, draft: CodeReviewPolicyConfig, error?: ApiError, retainedOnly = false) => {
      // Requests started in different workspace QueryClients may finish out of order.
      const results = resultsByOrg.get(org) ?? new Map<string, FieldResult>();
      resultsByOrg.set(org, results);
      for (const edit of policyFieldEdits(draft)) {
        const key = JSON.stringify(edit.path);
        const previous = results.get(key);
        if (retainedOnly && (!previous?.failure || previous.order !== edit.order)) continue;
        if (previous && (previous.order > edit.order || (previous.order === edit.order && !previous.failure))) continue;
        const result: FieldResult = { path: edit.path, order: edit.order };
        if (error) result.failure = { value: edit.value, error, source: sourceByConfig.get(draft) };
        results.set(key, result);
      }
      const outcomes = [...results.values()];
      const failed = outcomes.flatMap((outcome) => {
        if (!outcome.failure) return [];
        if (outcomes.some((other) => other.order > outcome.order && overlappingPolicyFields(outcome.path, other.path))) {
          delete outcome.failure;
          return [];
        }
        return [{ path: outcome.path, order: outcome.order, ...outcome.failure }];
      }).sort((a, b) => a.order - b.order);
      const latest = failed.at(-1);
      if (!latest) {
        if (organization.read(org)) organization.change(org, undefined);
        return;
      }
      const retry = policyDraftFromFields(draft, failed.map(({ path, order, value }) => ({ path, order, value })));
      organizationByConfig.set(retry, org);
      sourceByConfig.set(retry, latest.source ?? "manual");
      organization.change(org, { error: latest.error, draft: retry });
    },
    discardOrganization,
    retryOrganization: (org: string, saved: CodeReviewPolicyConfig) => {
      const pending = organization.read(org);
      if (!pending || pendingRetries.read(org)) return;
      const confirmed = savedPolicyFields(pending.draft, saved);
      if (confirmed.length) session.settleOrganization(org, policyDraftFromFields(pending.draft, confirmed));
      const remaining = organization.read(org);
      if (!remaining) return;
      const retry = retryPolicyDraft(remaining.draft);
      organizationByConfig.set(retry, org);
      sourceByConfig.set(retry, sourceByConfig.get(remaining.draft) ?? "manual");
      // Keep these fields pending at the retry's order until the retry settles.
      session.settleOrganization(org, retry, remaining.error);
      retryOwners.set(retry, org);
      pendingRetries.change(org, true);
      return retry;
    },
    organizationByConfig,
    sourceByConfig,
    coalesceOrganization: (queued: CodeReviewPolicyConfig, incoming: CodeReviewPolicyConfig) => {
      const merged = coalesceCodeReviewPolicy(queued, incoming);
      const retryOwner = retryOwners.get(queued) ?? retryOwners.get(incoming);
      if (retryOwner) retryOwners.set(merged, retryOwner);
      sourceByConfig.set(merged, sourceByConfig.get(incoming) ?? "manual");
      const organization = organizationByConfig.get(incoming);
      if (organization !== undefined) organizationByConfig.set(merged, organization);
      return merged;
    },
    isActive: () => active,
    activate: () => { active = true; },
    deactivate: () => { active = false; },
  };
  return session;
}

type CodeReviewDraftSession = ReturnType<typeof createCodeReviewDraftSession>;

export const CodeReviewDraftsContext = createContext<CodeReviewDraftSession | null>(null);

export function useCodeReviewDrafts() {
  const drafts = useContext(CodeReviewDraftsContext);
  if (!drafts) throw new Error("Code review drafts require an authenticated dashboard");
  return drafts;
}

export function useCodeReviewDraftSession(userId: string | undefined, isUnauthorized: boolean) {
  const [session, setSession] = useState(() => ({
    principal: userId ?? null,
    drafts: createCodeReviewDraftSession(),
  }));

  useLayoutEffect(() => {
    session.drafts.activate();
    return session.drafts.deactivate;
  }, [session]);

  // A workspace cache swap may temporarily unload /auth/me. Keep the last
  // confirmed principal until auth resolves, and discard its drafts on logout.
  const principal = isUnauthorized ? null : userId ?? session.principal;
  if (principal !== session.principal) {
    setSession({ principal, drafts: createCodeReviewDraftSession() });
  }
  return session.drafts;
}

"use client";

import { createContext, useContext, useLayoutEffect, useState } from "react";
import type { ApiError } from "@/lib/api";
import { coalesceCodeReviewPolicy } from "@/lib/code-review-autosave";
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
  return {
    repository: createPolicyDraftStore<RepositoryPolicyDraftState>(),
    organization: createPolicyDraftStore<OrganizationPolicyDraft>(),
    organizationByConfig,
    sourceByConfig,
    coalesceOrganization: (queued: CodeReviewPolicyConfig, incoming: CodeReviewPolicyConfig) => {
      const merged = coalesceCodeReviewPolicy(queued, incoming);
      sourceByConfig.set(merged, sourceByConfig.get(incoming) ?? "manual");
      const organization = organizationByConfig.get(incoming);
      if (organization !== undefined) organizationByConfig.set(merged, organization);
      return merged;
    },
    isActive: () => active,
    activate: () => { active = true; },
    deactivate: () => { active = false; },
  };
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

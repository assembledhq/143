import { replaceEqualDeep } from "@tanstack/react-query";
import type { CodeReviewPolicyConfig, CodeReviewResolvedPolicy, SingleResponse } from "@/lib/types";

export type PolicyPatch = { [key: string]: unknown };
const patches = new WeakMap<CodeReviewPolicyConfig, PolicyPatch>();
const bases = new WeakMap<CodeReviewPolicyConfig, PolicyPatch>();
const isObject = (value: unknown): value is PolicyPatch => value !== null && typeof value === "object" && !Array.isArray(value);
export type PolicyFieldEdit = { path: string[]; order: number; value: unknown };
const fields = new WeakMap<CodeReviewPolicyConfig, PolicyFieldEdit[]>();
let nextEditOrder = 0;

function patchFields(patch: PolicyPatch, order: number, parent: string[] = []): PolicyFieldEdit[] {
  return Object.entries(patch).flatMap(([key, value]) => {
    const path = [...parent, key];
    return isObject(value) && Object.keys(value).length ? patchFields(value, order, path) : [{ path, order, value }];
  });
}

export function overlappingPolicyFields(a: string[], b: string[]): boolean {
  return a.slice(0, Math.min(a.length, b.length)).every((key, i) => key === b[i]);
}

export function policyFieldEdits(config: CodeReviewPolicyConfig): PolicyFieldEdit[] {
  return fields.get(config) ?? [];
}

// Compare the merge-patch result so deletions and arrays follow the same rules as the write.
export function savedPolicyFields(draft: CodeReviewPolicyConfig, saved: CodeReviewPolicyConfig): PolicyFieldEdit[] {
  const config = saved as unknown as PolicyPatch;
  const applied = replaceEqualDeep(config, policyMerge(config, policyPatchFor(draft)));
  const valueAt = (root: PolicyPatch, path: string[]) => path.reduce<unknown>((value, key) => isObject(value) ? value[key] : undefined, root);
  return policyFieldEdits(draft).filter(({ path }) => {
    const current = valueAt(config, path);
    const requested = valueAt(applied, path);
    if (path.length === 1 && (path[0] === "review_instructions" || path[0] === "automated_approval_policy") &&
        typeof current === "string" && typeof requested === "string") {
      return current.trim() === requested.trim();
    }
    return current === requested;
  });
}

export function policyMerge(target: PolicyPatch, patch: PolicyPatch): PolicyPatch {
  const result = { ...target };
  for (const [key, value] of Object.entries(patch)) {
    if (value === null) delete result[key];
    else result[key] = isObject(value) ? policyMerge(isObject(result[key]) ? result[key] : {}, value) : value;
  }
  return result;
}

export function policyDiff(before: PolicyPatch, after: PolicyPatch): PolicyPatch {
  const result: PolicyPatch = {};
  for (const key of new Set([...Object.keys(before), ...Object.keys(after)])) {
    if (JSON.stringify(before[key]) === JSON.stringify(after[key])) continue;
    if (!(key in after)) result[key] = null;
    else if (isObject(before[key]) && isObject(after[key])) result[key] = policyDiff(before[key], after[key]);
    else result[key] = after[key];
  }
  return result;
}

// Each editor records its changed fields before the optimistic cache changes.
export function trackPolicyDraft(base: CodeReviewPolicyConfig, next: CodeReviewPolicyConfig): CodeReviewPolicyConfig {
  const patch = policyDiff(base as unknown as PolicyPatch, next as unknown as PolicyPatch);
  patches.set(next, patch);
  fields.set(next, patchFields(patch, ++nextEditOrder));
  bases.set(next, base as unknown as PolicyPatch);
  return next;
}
export function policyPatchFor(config: CodeReviewPolicyConfig): PolicyPatch {
  const patch = patches.get(config);
  if (!patch) throw new Error("Policy edit is missing its changed-field patch");
  return patch;
}
export function applyCodeReviewPolicyOptimistic(prev: unknown, config: CodeReviewPolicyConfig): unknown {
  const previous = prev as SingleResponse<CodeReviewResolvedPolicy> | undefined;
  if (!previous?.data) return previous;
  return { ...previous, data: { ...previous.data, config: policyMerge(previous.data.config as unknown as PolicyPatch, policyPatchFor(config)) } };
}

// Compose against the queued edit's base, including parent resets.
export function coalesceCodeReviewPolicy(a: CodeReviewPolicyConfig, b: CodeReviewPolicyConfig): CodeReviewPolicyConfig {
  const base = bases.get(a);
  if (!base) throw new Error("Policy edit is missing its original base");
  const final = policyMerge(policyMerge(base, policyPatchFor(a)), policyPatchFor(b));
  const result = { ...b };
  const patch = policyDiff(base, final);
  patches.set(result, patch);
  const originals = [...policyFieldEdits(a), ...policyFieldEdits(b)];
  fields.set(result, patchFields(patch, 0).map((field) => {
    const matching = originals.filter((original) => overlappingPolicyFields(original.path, field.path));
    return { ...field, order: Math.max(0, ...matching.map((original) => original.order)) };
  }));
  bases.set(result, base);
  return result;
}

// Rebuild a retry from its remaining merge-patch leaves. Arrays and clears are atomic.
export function policyDraftFromFields(origin: CodeReviewPolicyConfig, remaining: PolicyFieldEdit[]): CodeReviewPolicyConfig {
  const patch: PolicyPatch = {};
  for (const { path, value } of remaining) {
    let target = patch;
    for (const key of path.slice(0, -1)) {
      if (!isObject(target[key])) target[key] = {};
      target = target[key] as PolicyPatch;
    }
    target[path[path.length - 1]] = value;
  }
  const base = bases.get(origin);
  if (!base) throw new Error("Policy edit is missing its original base");
  const config = policyMerge(base, patch) as unknown as CodeReviewPolicyConfig;
  bases.set(config, base);
  fields.set(config, remaining);
  patches.set(config, patch);
  return config;
}

export function retryPolicyDraft(draft: CodeReviewPolicyConfig): CodeReviewPolicyConfig {
  const order = ++nextEditOrder;
  return policyDraftFromFields(draft, policyFieldEdits(draft).map((edit) => ({ ...edit, order })));
}

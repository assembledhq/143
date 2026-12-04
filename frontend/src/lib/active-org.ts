// Per-tab active org selection. Stored in sessionStorage so each browser tab
// can independently focus a different org without stomping its siblings; the
// backend's X-Active-Org-ID header cascade makes this cheap (no server-side
// session churn). The key name is load-bearing — the API request interceptor
// in ./api.ts reads the same key.

const ACTIVE_ORG_KEY = 'active_org_id';
let selectionVersion = 0;
export const WORKSPACE_CHANGED_MESSAGE = 'The workspace changed before this edit could be saved. Return to the original workspace to try again.';

// Distinguish returning to an organization from staying in it. Queued work
// belongs to the visit when the user edited, even if the tab returns to it.
export function getActiveOrgSelectionVersion(): number {
  return selectionVersion;
}

export function isCurrentWorkspace(id: string | null, version: number): boolean {
  return getActiveOrgId() === id && getActiveOrgSelectionVersion() === version;
}

export const ACTIVE_ORG_CHANGED_EVENT = 'active-org-changed';
export const RETURNED_WORKSPACE_SETTINGS_SAVED_EVENT = 'returned-workspace-settings-saved';
export const ORG_MEMBERSHIP_REVOKED_EVENT = 'org-membership-revoked';

export function getActiveOrgId(): string | null {
  if (typeof window === 'undefined') return null;
  try {
    return window.sessionStorage.getItem(ACTIVE_ORG_KEY);
  } catch {
    return null;
  }
}

export function setActiveOrgId(id: string | null): void {
  if (typeof window === 'undefined') return;
  const previous = getActiveOrgId();
  try {
    if (id) {
      window.sessionStorage.setItem(ACTIVE_ORG_KEY, id);
    } else {
      window.sessionStorage.removeItem(ACTIVE_ORG_KEY);
    }
  } catch {
    return;
  }
  if (id !== previous) selectionVersion++;
  window.dispatchEvent(new CustomEvent(ACTIVE_ORG_CHANGED_EVENT, { detail: { id } }));
}

export function subscribeActiveOrg(listener: () => void): () => void {
  window.addEventListener(ACTIVE_ORG_CHANGED_EVENT, listener);
  return () => window.removeEventListener(ACTIVE_ORG_CHANGED_EVENT, listener);
}

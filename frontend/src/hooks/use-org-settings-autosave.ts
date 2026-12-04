"use client";

import { useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";
import {
  applyOrgSettingsPatch,
  coalesceSettingsPatch,
  RETURNED_WORKSPACE_SETTINGS_SAVED_EVENT,
  type ReturnedWorkspaceSettingsSavedDetail,
  type SettingsPatch,
} from "@/lib/settings-autosave";
import type { MembershipsResponse, SingleResponse } from "@/lib/types";
import { getActiveOrgId, getActiveOrgSelectionVersion } from "@/lib/active-org";
import { useAutosave } from "@/hooks/useAutosave";

export function useOrgSettingsAutosave() {
  const queryClient = useQueryClient();
  return useAutosave<SettingsPatch>({
    queryKey: queryKeys.settings.all,
    mutationFn: async (payload) => {
      const visit = getActiveOrgSelectionVersion();
      const response = await api.settings.update(payload);
      // A refresh triggered by an earlier visit can overlap this write.
      await queryClient.cancelQueries({ queryKey: queryKeys.settings.all, exact: true });
      if (visit !== getActiveOrgSelectionVersion() && response.data.id === getActiveOrgId()) {
        window.dispatchEvent(new CustomEvent<ReturnedWorkspaceSettingsSavedDetail>(
          RETURNED_WORKSPACE_SETTINGS_SAVED_EVENT,
          { detail: { organizationId: response.data.id, originatingClient: queryClient } },
        ));
      }
      queryClient.setQueryData(queryKeys.settings.all, response);
      if (payload.name !== undefined) {
        queryClient.setQueryData<SingleResponse<MembershipsResponse> | undefined>(
          queryKeys.auth.memberships,
          (previous) => {
            if (!previous?.data) return previous;
            return {
              ...previous,
              data: {
                ...previous.data,
                memberships: previous.data.memberships.map((membership) =>
                  membership.org_id === response.data.id
                    ? { ...membership, org_name: response.data.name }
                    : membership,
                ),
              },
            };
          },
        );
      }
      void queryClient.invalidateQueries({ queryKey: ["audit-logs", "latest"] });
      return response;
    },
    applyOptimistic: applyOrgSettingsPatch,
    coalesce: coalesceSettingsPatch,
    invalidateOnSettled: false,
  });
}

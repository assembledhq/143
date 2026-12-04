"use client";

import { useSyncExternalStore } from "react";
import { useQuery } from "@tanstack/react-query";
import { getActiveOrgId, subscribeActiveOrg } from "@/lib/active-org";
import { api } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";
import type { Organization, SingleResponse } from "@/lib/types";

export function useWorkspaceSettings() {
  const workspaceId = useSyncExternalStore(subscribeActiveOrg, getActiveOrgId, () => null);
  const query = useQuery<SingleResponse<Organization>>({
    queryKey: queryKeys.settings.all,
    queryFn: () => api.settings.get(),
    enabled: Boolean(workspaceId),
  });
  const organization = workspaceId && query.data?.data?.id === workspaceId ? query.data.data : undefined;
  return { workspaceId, organization, query };
}

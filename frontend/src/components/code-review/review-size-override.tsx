"use client";

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { StatusLabel } from "@/components/status-label";
import { Button } from "@/components/ui/button";
import { DisabledTooltip } from "@/components/ui/disabled-tooltip";
import { ErrorNotice } from "@/components/ui/error-notice";
import { api, ApiError } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";

export function useReviewSchedule(prID: string, enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.codeReviews.schedule(prID),
    queryFn: async () => {
      try {
        return await api.codeReviews.getSchedule(prID);
      } catch (error) {
        if (error instanceof ApiError && error.code === "CODE_REVIEW_NOT_FOUND") return null;
        throw error;
      }
    },
    enabled: enabled && Boolean(prID),
    retry: false,
  });
}

export function ReviewSizeOverride({ prID, canManage, busy, onRestored, onPendingChange }: {
  prID: string;
  canManage: boolean;
  busy?: boolean;
  onRestored?: () => void;
  onPendingChange?: (pending: boolean) => void;
}) {
  const client = useQueryClient();
  const restore = useMutation({
    mutationFn: () => api.codeReviews.restoreSizeLimits(prID),
    onMutate: () => onPendingChange?.(true),
    onSuccess: (schedule) => {
      client.setQueryData(queryKeys.codeReviews.schedule(prID), schedule);
      void client.invalidateQueries({ queryKey: ["code-review-schedules"] });
      onRestored?.();
    },
    onSettled: () => onPendingChange?.(false),
  });
  const disabled = Boolean(busy || restore.isPending);
  return <div className="space-y-2">
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
      <StatusLabel label="Size limit override saved for this PR" tone="warning" />
      {canManage ? <DisabledTooltip disabled={disabled} content="Wait for the current review request or settings change to finish.">
        <Button variant="outline" size="sm" disabled={disabled} onClick={() => restore.mutate()}>Restore size limits</Button>
      </DisabledTooltip> : null}
    </div>
    {restore.isError ? <ErrorNotice title="Size limits could not be restored" description={restore.error.message} /> : null}
  </div>;
}

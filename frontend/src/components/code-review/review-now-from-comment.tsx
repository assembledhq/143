"use client";

import { useQuery } from "@tanstack/react-query";
import { parseAsBoolean, parseAsString, useQueryState } from "nuqs";
import { api } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";
import { ReviewRequestDialog } from "./review-request-dialog";

const sessionIDPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** A GitHub comment link opens a read-only confirmation, never an automatic POST. */
export function ReviewNowFromComment({ canManage }: { canManage: boolean }) {
  const [sessionID, setSessionID] = useQueryState("review_now", parseAsString);
  const [overrideSizeLimits, setOverrideSizeLimits] = useQueryState("override_size_limits", parseAsBoolean);
  const [useReviewHistory, setUseReviewHistory] = useQueryState("use_review_history", parseAsBoolean);
  const validID = Boolean(sessionID && sessionIDPattern.test(sessionID));
  const review = useQuery({
    queryKey: ["code-review-link", sessionID],
    queryFn: () => api.codeReviews.get(sessionID!),
    enabled: validID,
    retry: false,
  });
  const target = review.data?.data;
  const repositoryID = target?.repository_id;
  const policy = useQuery({
    queryKey: queryKeys.codeReviews.repositoryPolicy(repositoryID),
    queryFn: () => api.codeReviews.getRepositoryPolicy(repositoryID!),
    enabled: Boolean(repositoryID) && canManage,
  });
  const close = () => { void setSessionID(null); void setOverrideSizeLimits(null); void setUseReviewHistory(null); };
  const available = policy.data?.data.capabilities?.scheduling === true;
  const error = !validID ? "This review link is invalid."
    : review.isError ? "This review could not be loaded. Check that you have the correct organization selected and access to this PR."
    : target && !repositoryID ? "The repository for this review could not be determined."
    : policy.isError ? "Review settings could not be loaded." : undefined;
  const unavailable = !canManage ? "An organization member or admin must request the review."
    : policy.data?.data.config?.enabled === false ? "Code reviews are disabled for this repository."
    : !available ? "Review scheduling is not enabled for this installation." : undefined;

  return <ReviewRequestDialog
    key={sessionID}
    open={Boolean(sessionID)}
    onClose={close}
    mode="review_now"
    target={target}
    loading={validID && (review.isPending || (canManage && Boolean(repositoryID) && policy.isPending))}
    error={error}
    unavailable={unavailable}
    overrideReviewSessionID={policy.data?.data.config?.risk_policy?.allow_size_limit_override === true ? sessionID ?? undefined : undefined}
    defaultOverrideSizeLimits={overrideSizeLimits === true}
    reviewHistoryAvailable={policy.data?.data.capabilities?.review_history === true}
    defaultUseReviewHistory={useReviewHistory === true}
  />;
}

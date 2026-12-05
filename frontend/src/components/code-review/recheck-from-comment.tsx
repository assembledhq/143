"use client";

import { useQuery } from "@tanstack/react-query";
import { parseAsString, useQueryState } from "nuqs";
import { api } from "@/lib/api";
import { queryKeys } from "@/lib/query-keys";
import { ReviewRequestDialog } from "./review-request-dialog";

const uuidPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** A GitHub link opens a read-only confirmation; only the button sends a request. */
export function RecheckFromComment({ canManage }: { canManage: boolean }) {
  const [assessmentID, setAssessmentID] = useQueryState("recheck", parseAsString);
  const validID = Boolean(assessmentID && uuidPattern.test(assessmentID));
  const assessment = useQuery({
    queryKey: ["code-review-assessment-link", assessmentID],
    queryFn: () => api.codeReviews.assessment(assessmentID!),
    enabled: validID,
    retry: false,
  });
  const target = assessment.data?.data;
  const repositoryID = target?.repository_id;
  const policy = useQuery({
    queryKey: queryKeys.codeReviews.repositoryPolicy(repositoryID),
    queryFn: () => api.codeReviews.getRepositoryPolicy(repositoryID!),
    enabled: Boolean(repositoryID) && canManage,
  });
  const close = () => { void setAssessmentID(null); };
  const error = !validID ? "This re-check link is invalid."
    : assessment.isError ? "This assessment could not be loaded. Check that you have the correct organization selected and access to this PR."
    : target && !repositoryID ? "The repository for this review could not be determined."
    : policy.isError ? "Review settings could not be loaded." : undefined;
  const unavailable = !canManage ? "An organization member or admin must request the review."
    : target?.status !== "completed" ? "Evidence can be re-checked after the review is completed."
    : policy.data?.data.config?.enabled === false ? "Code reviews are disabled for this repository."
    : !policy.data?.data.capabilities?.conditional_recheck ? "Evidence re-checks are not enabled for this installation."
    : !policy.data?.data.config.continuation_policy?.enabled ? "An administrator must enable review continuation." : undefined;

  return <ReviewRequestDialog
    key={assessmentID}
    open={Boolean(assessmentID)}
    onClose={close}
    mode="recheck"
    target={target}
    loading={validID && (assessment.isPending || (canManage && Boolean(repositoryID) && policy.isPending))}
    error={error}
    unavailable={unavailable}
    assessmentID={validID ? assessmentID! : undefined}
  />;
}

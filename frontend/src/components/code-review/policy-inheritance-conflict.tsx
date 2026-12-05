"use client";

import Link from "next/link";
import { useQuery } from "@tanstack/react-query";
import { ErrorNotice } from "@/components/ui/error-notice";
import { api, type ApiError } from "@/lib/api";
import { policyInheritanceConflicts, repositoryReviewPolicyHref } from "@/lib/repository-review-policy";

export function PolicyInheritanceConflict({ error, organizationID, repositoryName, onSelectRepository }: {
  error: ApiError;
  organizationID: string | null;
  repositoryName: (id: string) => string | undefined;
  onSelectRepository?: (id: string) => void;
}) {
  const conflicts = policyInheritanceConflicts(error.details);
  const historical = useQuery({
    queryKey: ["repositories", organizationID, "including-disconnected"],
    queryFn: () => api.repositories.list({ includeDisconnected: true }),
    enabled: Boolean(organizationID) && conflicts.some(({ id }) => !repositoryName(id)),
  });
  return <ErrorNotice title={error.message} description={conflicts.length ? conflicts.map(({ id, fields }) => {
    const name = repositoryName(id) ?? historical.data?.data.find((repo) => repo.org_id === organizationID && repo.id === id)?.full_name ?? `Repository ${id}`;
    return <span key={id} className="block">
      <Link className="font-medium underline underline-offset-4" href={repositoryReviewPolicyHref(id)} prefetch={false}
        onClick={(event) => {
          if (!onSelectRepository || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
          event.preventDefault();
          onSelectRepository(id);
        }}>{name}</Link>{fields.length ? ` (${fields.join(", ")})` : ""}
    </span>;
  }) : undefined} />;
}

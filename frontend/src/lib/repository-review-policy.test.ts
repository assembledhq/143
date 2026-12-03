import { describe, expect, it } from "vitest";
import { updatePolicyDraft } from "./repository-review-policy";

describe("repository policy draft source", () => {
  const original = {
    revision: { organization_version: 7, repository_version: 4 },
    overridden_keys: ["automated_approval_policy"],
  };

  it("keeps an example's value without tagging a later manual edit as an example", () => {
    const example = updatePolicyDraft(original, undefined, "automated_approval_policy", {
      type: "set", value: "Review authentication changes.", source: "example",
    });
    expect(example.source).toBe("example");

    const manual = updatePolicyDraft(original, example, "inline_comment_limit", { type: "set", value: 3 });
    expect(manual).toEqual({
      expected_revision: original.revision,
      set: { automated_approval_policy: "Review authentication changes.", inline_comment_limit: 3 },
      inherit: [],
    });
  });
});

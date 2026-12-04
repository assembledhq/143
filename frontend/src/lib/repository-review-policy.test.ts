import { assert, describe, expect, it } from "vitest";
import { repositoryPolicyPatch, updatePolicyDraft } from "./repository-review-policy";

describe("repository policy draft source", () => {
  const original = {
    revision: { organization_version: 7, repository_version: 4 },
    overridden_keys: ["automated_approval_policy"],
  };

  const example = { type: "set", value: "Review authentication changes.", source: "example" } as const;
  const manual = { type: "set", value: 3 } as const;
  const guidance = "automated_approval_policy";
  const limit = "inline_comment_limit";

  it.each([true, false])("records mixed provenance regardless of edit order (example first: %s)", (exampleFirst) => {
    const draft = exampleFirst
      ? updatePolicyDraft(original, updatePolicyDraft(original, undefined, guidance, example), limit, manual)
      : updatePolicyDraft(original, updatePolicyDraft(original, undefined, limit, manual), guidance, example);
    assert.isDefined(draft);
    expect(repositoryPolicyPatch(draft)).toEqual({
      expected_revision: original.revision,
      set: { automated_approval_policy: "Review authentication changes.", inline_comment_limit: 3 },
      inherit: [],
      source: "mixed",
    });
  });

  it("uses the source of each surviving change when an edit is replaced or released", () => {
    const pin = updatePolicyDraft(original, undefined, guidance, example);
    const both = updatePolicyDraft(original, pin, limit, manual);
    const undoLimit = updatePolicyDraft(original, both, limit, { type: "inherit" });
    assert.isDefined(undoLimit);
    expect(repositoryPolicyPatch(undoLimit).source).toBe("example");
    const replaceExample = updatePolicyDraft(original, undoLimit, guidance, { type: "set", value: "Edited guidance." });
    assert.isDefined(replaceExample);
    expect(repositoryPolicyPatch(replaceExample).source).toBeUndefined();
    const inheritGuidance = updatePolicyDraft(original, pin, guidance, { type: "inherit" });
    assert.isDefined(inheritGuidance);
    expect(repositoryPolicyPatch(inheritGuidance)).toEqual({
      expected_revision: original.revision, set: {}, inherit: [guidance], source: undefined,
    });
  });

  it("drops the revision when the last local customization returns to inheritance", () => {
    const change = updatePolicyDraft(original, undefined, limit, manual);
    const undone = updatePolicyDraft(original, change, limit, { type: "inherit" });
    expect(undone).toBeUndefined();
    const refreshed = { ...original, revision: { organization_version: 8, repository_version: 4 } };
    expect(updatePolicyDraft(refreshed, undone, limit, manual)?.expected_revision).toEqual(refreshed.revision);
  });
});

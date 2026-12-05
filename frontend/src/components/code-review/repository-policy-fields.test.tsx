import { describe, expect, it, vi } from "vitest";
import { renderWithProviders, screen, userEvent } from "@/test/test-utils";
import { PolicyReviewersEditor, PolicyValueSummary } from "./repository-policy-fields";
import type { CodeReviewDescriptionRequirement } from "@/lib/types";

it.each<[Partial<CodeReviewDescriptionRequirement>, string]>([
  [{ applies_when: { kind: "nontrivial", min_files_changed: 10, min_lines_changed: 1000 } },
    "At least 2 files or 31 changed lines. Configured for 10 files or 1000 changed lines."],
  [{ applies_when: { kind: "nontrivial", min_files_changed: 1, min_lines_changed: 5 } },
    "At least 1 file or 5 changed lines"],
  [{ applicability: "nontrivial" }, "At least 2 files or 31 changed lines"],
  [{ applicability: "nontrivial", applies_when: { min_files_changed: 10 } }, "All pull requests"],
  [{ applies_when: { kind: "nontrivial", path_patterns: ["web/**"] } },
    "At least 2 files or 31 changed lines or a path matching web/**"],
  [{ applies_when: { kind: "paths", path_patterns: ["web/**"], min_files_changed: 5 } },
    "at least 5 files or a path matching web/**"],
  [{ applies_when: { kind: "paths" } }, "All pull requests"],
])("shows effective description requirement conditions for previews and history (%j)", (rule, expected) => {
  renderWithProviders(<PolicyValueSummary value={{ title: "Test evidence", prompt: "Show test results.", ...rule }} />);
  expect(screen.getByText(`General evidence · ${expected}`)).toBeVisible();
});

describe("ranked reviewer model selection", () => {
  const groups = [
    { key: "claude_code", label: "Claude Code", models: [] },
    { key: "codex", label: "Codex", models: ["gpt-5.4"] },
  ];
  const explicit = [{ agent_type: "codex", model: "gpt-5.4", reasoning_effort: "high" }];
  const claudeDefault = { agent_type: "claude_code", model: null, reasoning_effort: "high" };
  const codexDefault = { ...explicit[0], model: null };

  it("adds a reviewer with a model when the panel uses explicit models", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderWithProviders(<PolicyReviewersEditor choices={explicit} groups={groups} onChange={onChange} />);
    await user.click(screen.getByRole("button", { name: "Add reviewer" }));
    expect(onChange).toHaveBeenCalledExactlyOnceWith([...explicit, ...explicit]);
  });

  it("switches agents without leaving part of a panel using explicit models", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderWithProviders(<PolicyReviewersEditor choices={[...explicit, ...explicit]} groups={groups} onChange={onChange} />);
    await user.click(screen.getByRole("combobox", { name: "reviewer 1 agent" }));
    await user.click(await screen.findByRole("option", { name: "Claude Code" }));
    expect(onChange).not.toHaveBeenCalled();
    expect(screen.getByRole("status")).toHaveTextContent("Switch the panel to agent defaults before selecting Claude Code");
  });

  it("keeps the draft intact when a different reviewer cannot take an explicit model", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderWithProviders(<PolicyReviewersEditor choices={[codexDefault, claudeDefault]} groups={groups} onChange={onChange} />);
    await user.click(screen.getByRole("combobox", { name: "reviewer 1 model" }));
    await user.click(await screen.findByRole("option", { name: /GPT-5.4/i }));
    expect(onChange).not.toHaveBeenCalled();
    expect(screen.getByRole("status")).toHaveTextContent("Replace the Claude Code reviewer with an agent that has a selectable model");
  });
});

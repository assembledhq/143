import { describe, expect, it, vi } from "vitest";
import { renderWithProviders, screen, userEvent } from "@/test/test-utils";
import { PolicyReviewersEditor } from "./repository-policy-fields";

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

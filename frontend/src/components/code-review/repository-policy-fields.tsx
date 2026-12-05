"use client";

import { useId, useState } from "react";
import { Button } from "@/components/ui/button";
import { DisabledTooltip } from "@/components/ui/disabled-tooltip";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { AGENTS_BY_KEY, modelOptionLabel, type AgentModelGroup } from "@/lib/agents";
import { getCodingAgentReasoningOptions } from "@/lib/coding-agent-reasoning";
import type { PolicyAgentChoice } from "@/lib/repository-review-policy";
import type { CodeReviewDescriptionRequirement as Requirement } from "@/lib/types";

export function PolicySelect({ label, value, onChange, options }: {
  label: string;
  value: string;
  onChange: (value: string) => void;
  options: { value: string; label: string }[];
}) {
  return <Select value={value} onValueChange={onChange}>
    <SelectTrigger aria-label={label}><SelectValue placeholder={label} /></SelectTrigger>
    <SelectContent>{options.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}</SelectContent>
  </Select>;
}

export const policyOutcomes = [
  { value: "comment_only", label: "Comment only" },
  { value: "approve_acceptable", label: "Approve acceptable changes" },
];

function requirementApplicability(requirement: Requirement): string {
  const rule = requirement.applies_when;
  const paths = rule?.path_patterns ?? [];
  const files = rule?.min_files_changed ?? 0;
  const lines = rule?.min_lines_changed ?? 0;
  const hasRule = rule?.kind || paths.length || files || lines;
  const kind = hasRule ? rule?.kind : requirement.applicability?.trim().toLowerCase();
  const fileCount = (count: number) => `${count} file${count === 1 ? "" : "s"}`;
  const lineCount = (count: number) => `${count} changed line${count === 1 ? "" : "s"}`;
  const configured = [files > 0 && fileCount(files), lines > 0 && lineCount(lines)].filter(Boolean);
  const pathMatch = `a path matching ${paths.join(", ")}`;
  if (kind === "paths" && paths.length) {
    return [...configured.map((threshold) => `at least ${threshold}`), pathMatch].join(" or ");
  }
  if (kind !== "nontrivial") return "All pull requests";
  // The worker also matches a nontrivial requirement at two files or 31 lines.
  const thresholds = [fileCount(Math.min(files || 2, 2)), lineCount(Math.min(lines || 31, 31))];
  const effective = [`At least ${thresholds.join(" or ")}`, ...(paths.length ? [pathMatch] : [])].join(" or ");
  return files > 2 || lines > 31 ? `${effective}. Configured for ${configured.join(" or ")}.` : effective;
}

export function PolicyValueSummary({ value }: { value: unknown }) {
  if (typeof value === "boolean") return <span>{value ? "On" : "Off"}</span>;
  if (typeof value === "number") return <span>{value}</span>;
  if (typeof value === "string") return <span className="whitespace-pre-wrap break-words">{policyOutcomes.find((option) => option.value === value)?.label ?? (value || "Empty")}</span>;
  if (Array.isArray(value)) {
    if (value.length === 0) return <span>Empty list</span>;
    return <ol className="list-decimal space-y-2 pl-5">{value.map((item, index) =>
      <li key={index}><PolicyValueSummary value={item} /></li>
    )}</ol>;
  }
  if (!value || typeof value !== "object") return <span>Unavailable</span>;
  if ("agent_type" in value) {
    const choice = value as PolicyAgentChoice;
    return <span>{AGENTS_BY_KEY[choice.agent_type]?.label ?? choice.agent_type} · {choice.model ? modelOptionLabel(choice.model) : "Default model"} · {choice.reasoning_effort} effort</span>;
  }
  if ("title" in value && "prompt" in value) {
    const requirement = value as Requirement;
    return <div className="space-y-1">
      <p className="font-medium">{requirement.title} · {requirement.required ? "Required" : "Optional"}</p>
      <p className="text-muted-foreground">{requirement.evidence_kind === "visual" ? "Visual evidence" : "General evidence"} · {requirementApplicability(requirement)}</p>
      <p className="whitespace-pre-wrap break-words">{requirement.prompt}</p>
    </div>;
  }
  // Some historical comparisons expose fields from older policy shapes.
  return <dl className="space-y-1">{Object.entries(value).map(([key, item]) =>
    <div key={key}><dt className="font-medium">{key.replaceAll("_", " ")}</dt><dd><PolicyValueSummary value={item} /></dd></div>
  )}</dl>;
}

function OrderedActions({ label, index, length, min, remove, move }: {
  label: string;
  index: number;
  length: number;
  min: number;
  remove: () => void;
  move: (offset: number) => void;
}) {
  return <div className="flex flex-wrap gap-2">
    <DisabledTooltip disabled={index === 0} content="This item is already first.">
      <Button type="button" size="sm" variant="outline" disabled={index === 0} aria-label={`Move ${label} up`} onClick={() => move(-1)}>Move up</Button>
    </DisabledTooltip>
    <DisabledTooltip disabled={index === length - 1} content="This item is already last.">
      <Button type="button" size="sm" variant="outline" disabled={index === length - 1} aria-label={`Move ${label} down`} onClick={() => move(1)}>Move down</Button>
    </DisabledTooltip>
    <DisabledTooltip disabled={length <= min} content={`Keep at least ${min} item.`}>
      <Button type="button" size="sm" variant="outline" disabled={length <= min} aria-label={`Remove ${label}`} onClick={remove}>Remove</Button>
    </DisabledTooltip>
  </div>;
}

function moveItem<T>(items: T[], index: number, offset: number): T[] {
  return items.map((item, position) => position === index ? items[index + offset] : position === index + offset ? items[index] : item);
}

export function PolicyRequirementsEditor({ items, onChange }: { items: Requirement[]; onChange: (items: Requirement[]) => void }) {
  const prefix = useId();
  return <div className="space-y-4">
    {items.map((item, index) => {
      const label = `requirement ${index + 1}`;
      const update = (patch: Partial<Requirement>) => onChange(items.map((entry, position) => position === index ? { ...entry, ...patch } : entry));
      const applicability = item.applies_when?.kind ?? "all";
      const id = `${prefix}-${item.key}`;
      return <div key={item.key} className="space-y-3 border-b border-border pb-4">
        <Label htmlFor={`${id}-title`}>{`Requirement ${index + 1} title`}</Label>
        <Input id={`${id}-title`} value={item.title} onChange={(event) => update({ title: event.target.value })} />
        <Label htmlFor={`${id}-prompt`}>Check instructions</Label>
        <Textarea id={`${id}-prompt`} value={item.prompt} onChange={(event) => update({ prompt: event.target.value })} />
        <div className="flex items-center gap-2">
          <Switch id={`${id}-required`} checked={item.required} onCheckedChange={(required) => update({ required })} />
          <Label htmlFor={`${id}-required`}>Required for approval</Label>
        </div>
        <p className="text-sm font-medium">Evidence type</p>
        <PolicySelect label={`Evidence type for ${label}`} value={item.evidence_kind ?? "general"} options={[{ value: "general", label: "General evidence" }, { value: "visual", label: "Visual evidence" }]} onChange={(kind) => update({ evidence_kind: kind as Requirement["evidence_kind"] })} />
        <p className="text-sm font-medium">Applies to</p>
        <PolicySelect label={`Applicability for ${label}`} value={applicability} options={[{ value: "all", label: "All pull requests" }, { value: "nontrivial", label: "Changes above a threshold" }, { value: "paths", label: "Matching paths" }]}
          onChange={(value) => {
            const kind = value as NonNullable<Requirement["applies_when"]>["kind"];
            update({ applicability: undefined, applies_when: kind === "nontrivial" ? { kind, min_files_changed: 1, min_lines_changed: 1 } : { kind } });
          }} />
        {applicability === "nontrivial" ? <div className="grid gap-2 sm:grid-cols-2">
          <div>
            <Label htmlFor={`${id}-files`}>Minimum files changed</Label>
            <Input id={`${id}-files`} type="number" min={0} value={item.applies_when?.min_files_changed ?? 0}
              onChange={(event) => update({ applies_when: { ...item.applies_when, min_files_changed: Number(event.target.value) } })} />
          </div>
          <div>
            <Label htmlFor={`${id}-lines`}>Minimum lines changed</Label>
            <Input id={`${id}-lines`} type="number" min={0} value={item.applies_when?.min_lines_changed ?? 0}
              onChange={(event) => update({ applies_when: { ...item.applies_when, min_lines_changed: Number(event.target.value) } })} />
          </div>
        </div> : null}
        {applicability === "paths" ? <PolicyLines label="Matching path patterns" items={item.applies_when?.path_patterns ?? []}
          onChange={(path_patterns) => update({ applies_when: { ...item.applies_when, path_patterns } })} /> : null}
        <OrderedActions label={label} index={index} length={items.length} min={1} remove={() => onChange(items.filter((_, position) => position !== index))}
          move={(offset) => onChange(moveItem(items, index, offset))} />
      </div>;
    })}
    <Button type="button" variant="outline" size="sm" onClick={() => onChange([...items, {
      key: `requirement-${crypto.randomUUID().slice(0, 8)}`, title: "", prompt: "", required: true, evidence_kind: "general", applies_when: { kind: "all" },
    }])}>Add requirement</Button>
  </div>;
}

export function PolicyLines({ label, items, onChange }: { label: string; items: string[]; onChange: (items: string[]) => void }) {
  const [text, setText] = useState(() => items.join("\n"));
  return <div>
    <Textarea aria-label={label} value={text} onChange={(event) => {
      const next = event.target.value;
      setText(next);
      onChange(next.split("\n").map((item) => item.trim()).filter(Boolean));
    }} />
    <p className="mt-1 text-xs text-muted-foreground">One per line, in order. Leave blank to clear the list.</p>
  </div>;
}

function effortOptions(agent: string) {
  const values = getCodingAgentReasoningOptions(agent);
  return (values.length ? values : [{ value: "high", label: "High" }]).map((entry) => ({ value: entry.value, label: entry.label }));
}

function modelOptions(agent: string, groups: AgentModelGroup[], current?: string | null) {
  const models = groups.find((group) => group.key === agent)?.models ?? AGENTS_BY_KEY[agent]?.models ?? [];
  return [...new Set([...models, ...(current ? [current] : [])])];
}

export function PolicyAgentEditor({ label, choice, groups, defaultModel, onChange }: {
  label: string;
  choice: PolicyAgentChoice;
  groups: AgentModelGroup[];
  defaultModel?: boolean;
  onChange: (choice: PolicyAgentChoice) => void;
}) {
  const agents = [...new Set([...groups.map((group) => group.key), choice.agent_type])];
  const options = modelOptions(choice.agent_type, groups, choice.model).map((model) => ({ value: model, label: modelOptionLabel(model) }));
  return <div className="grid gap-2 sm:grid-cols-3">
    <div><p className="text-sm font-medium">Agent</p><PolicySelect label={`${label} agent`} value={choice.agent_type}
      options={agents.map((agent) => ({ value: agent, label: AGENTS_BY_KEY[agent]?.label ?? agent }))}
      onChange={(agent) => onChange({
        agent_type: agent,
        model: choice.model == null ? null : modelOptions(agent, groups)[0] ?? null,
        reasoning_effort: defaultEffort(agent),
      })} /></div>
    <div><p className="text-sm font-medium">Model</p><PolicySelect label={`${label} model`} value={choice.model ?? "default"}
      options={defaultModel ? [{ value: "default", label: "Agent default" }, ...options] : [{ value: "default", label: "Agent defaults for the panel" }, ...options]}
      onChange={(model) => onChange({ ...choice, model: model === "default" ? null : model })} /></div>
    <div><p className="text-sm font-medium">Reasoning effort</p><PolicySelect label={`${label} reasoning effort`} value={choice.reasoning_effort}
      options={effortOptions(choice.agent_type)} onChange={(reasoning_effort) => onChange({ ...choice, reasoning_effort })} /></div>
  </div>;
}

function defaultEffort(agent: string): string {
  const options = effortOptions(agent);
  return options.find((option) => option.value === "high")?.value ?? options[0].value;
}

export function PolicyReviewersEditor({ choices, groups, onChange }: { choices: PolicyAgentChoice[]; groups: AgentModelGroup[]; onChange: (choices: PolicyAgentChoice[]) => void }) {
  const [modelNotice, setModelNotice] = useState("");
  const pinnedCandidate = choices.find((choice) => choice.model != null);
  const explicit = Boolean(pinnedCandidate);

  const editReviewer = (index: number, next: PolicyAgentChoice) => {
    const panel = choices.map((entry, position) => position === index ? next : entry);
    if (!next.model) {
      if (explicit && next.agent_type !== choices[index].agent_type) {
        setModelNotice(`Switch the panel to agent defaults before selecting ${AGENTS_BY_KEY[next.agent_type]?.label ?? next.agent_type}, which has no selectable model.`);
        return;
      }
      setModelNotice("");
      onChange(panel.map((choice) => ({ ...choice, model: null })));
      return;
    }
    const withModels = panel.map((entry) => ({ ...entry, model: entry.model ?? modelOptions(entry.agent_type, groups)[0] ?? null }));
    const missing = withModels.find((entry) => !entry.model);
    if (missing) {
      setModelNotice(`Replace the ${AGENTS_BY_KEY[missing.agent_type]?.label ?? missing.agent_type} reviewer with an agent that has a selectable model before assigning explicit models to the panel.`);
      return;
    }
    setModelNotice("");
    onChange(withModels);
  };

  const addReviewer = () => {
    const group = explicit ? groups.find((candidate) => candidate.models.length > 0) : groups[0];
    const agent = group?.key ?? pinnedCandidate?.agent_type ?? choices[0]?.agent_type ?? "codex";
    const model = explicit ? group?.models[0] ?? pinnedCandidate?.model ?? null : null;
    setModelNotice("");
    onChange([...choices, { agent_type: agent, model, reasoning_effort: defaultEffort(agent) }]);
  };

  return <div className="space-y-4">
    {modelNotice ? <p role="status" className="text-sm text-muted-foreground">{modelNotice}</p> : null}
    {choices.map((choice, index) => {
      const label = `reviewer ${index + 1}`;
      return <div className="space-y-2" key={index}>
        <p className="font-medium">{`Reviewer ${index + 1}`}</p>
        <PolicyAgentEditor label={label} choice={choice} groups={groups} onChange={(next) => editReviewer(index, next)} />
        <OrderedActions label={label} index={index} length={choices.length} min={1} remove={() => {
          setModelNotice("");
          onChange(choices.filter((_, position) => position !== index));
        }}
          move={(offset) => onChange(moveItem(choices, index, offset))} />
      </div>;
    })}
    <DisabledTooltip disabled={choices.length >= 10} content="A panel can contain at most ten candidates.">
      <Button type="button" variant="outline" size="sm" disabled={choices.length >= 10} onClick={addReviewer}>Add reviewer</Button>
    </DisabledTooltip>
  </div>;
}

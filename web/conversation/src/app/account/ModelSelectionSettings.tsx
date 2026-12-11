import { useProjectSettingsDirty } from "../settings/projectSettingsDirty.ts";
import React from "react";
import { hubPath } from "../../runtime/basePath.ts";

import { Button } from "../../components/ui/button.tsx";
import { Combobox, ComboboxCollection, ComboboxEmpty, ComboboxGroup, ComboboxGroupLabel, ComboboxItem, ComboboxList, ComboboxPopup, ComboboxSearchInput, ComboboxTrigger } from "../../components/ui/combobox.tsx";
import { Input } from "../../components/ui/input.tsx";
import { Select, SelectButton, SelectItem, SelectPopup, SelectTrigger, SelectValue } from "../../components/ui/select.tsx";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table.tsx";
import { ToggleGroup, ToggleGroupItem } from "../../components/ui/toggle-group.tsx";
import type { CloudSelection } from "../../contracts/account.ts";
import type { PreferenceChoice } from "../../contracts/conversation.ts";
import { useClient } from "../client.ts";
import { SettingsRow, SettingsSection } from "../settings/settingsLayout.tsx";
import { AccountError } from "./api.ts";
import { ControlError, StatusDot, ToggleControl } from "./controls.tsx";
import { useAccountApi } from "./context.ts";
import { newKey } from "./idempotency.ts";
import { useMutation, useResource } from "./useResource.ts";

const EFFORTS = ["low", "medium", "high", "xhigh"];
const STAGE_ORDER = ["plan", "code", "rework", "review", "merge", "validator", "routine", "security_audit"];
const STAGE_BACKENDS: readonly Option[] = [
  { value: "", label: "Default backend" },
  { value: "codex", label: "Codex" },
  { value: "claude_code", label: "Claude Code" },
  { value: "antigravity", label: "Antigravity" },
  { value: "opencode", label: "OpenCode" },
  { value: "pi_agent", label: "Pi" },
];
const CUSTOM_MODEL_SENTINEL = "__custom_model__";
type SelectionStage = NonNullable<CloudSelection["stages"]>[string];
type Option = { value: string; label: string };
const title = (value: string) => value.replaceAll("_", " ").replace(/^./, (letter) => letter.toUpperCase());

function orderedStages(values: Readonly<Record<string, SelectionStage>>): [string, SelectionStage][] {
  const names = [...new Set([...STAGE_ORDER, ...Object.keys(values)])].sort((a, b) => {
    const rank = (name: string) => STAGE_ORDER.includes(name) ? STAGE_ORDER.indexOf(name) : STAGE_ORDER.length;
    return rank(a) - rank(b) || a.localeCompare(b);
  });
  return names.map((name) => [name, values[name] ?? {}]);
}

function Choice({ label, value, options, disabled, onChange }: {
  label: string; value: string; options: readonly Option[]; disabled: boolean; onChange: (value: string) => void;
}) {
  const choices = options.some((option) => option.value === value) ? options : [...options, { value, label: value || "Default" }];
  return <Select value={value} items={choices} disabled={disabled} onValueChange={(next) => { if (next !== null) onChange(next); }}>
    <SelectTrigger size="sm" aria-label={label}><SelectValue /></SelectTrigger>
    <SelectPopup>{choices.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}</SelectPopup>
  </Select>;
}

function EffortPicker({ label, value, disabled, onChange }: {
  label: string; value: string; disabled: boolean; onChange: (value: string) => void;
}) {
  const selected = value || "default";
  const options = [...EFFORTS, "default"];
  const values = options.includes(selected) ? options : [...options, selected];
  return <ToggleGroup aria-label={label} value={[selected]} disabled={disabled} onValueChange={(next) => { if (next.length > 0) onChange(next[0] === "default" ? "" : next[0]!); }}>
    {values.map((effort) => <ToggleGroupItem key={effort} value={effort} aria-label={`${label}: ${effort}`}>{effort}</ToggleGroupItem>)}
  </ToggleGroup>;
}

function backendMatchesProvider(backend: string, provider: string): boolean {
  const b = backend.trim().toLowerCase();
  const p = provider.trim().toLowerCase();
  if (!b || !p) return true;
  if (b === p) return true;
  if (b === "claude_code") return p.includes("claude") || p.includes("anthropic");
  if (b === "antigravity") return p.includes("antigravity") || p.includes("google") || p.includes("gemini");
  if (b === "codex") return p.includes("codex") || p.includes("openai");
  if (b === "pi_agent") return p === "pi" || p.includes("pi_agent");
  return p.includes(b);
}

function changeStageBackend(stage: SelectionStage, backend: string, models: readonly PreferenceChoice[]): SelectionStage {
  const trimmed = backend.trim();
  if (!trimmed) return { ...stage, backend: "" };
  const matching = models.filter((model) => model.id !== "auto" && backendMatchesProvider(trimmed, model.provider ?? ""));
  const current = stage.model?.trim() ?? "";
  const keepCurrent = Boolean(current) && matching.some((model) => model.id === current);
  const nextModel = keepCurrent ? current : matching[0]?.id;
  const { model: _model, ...rest } = stage;
  return nextModel ? { ...rest, backend: trimmed, model: nextModel } : { ...rest, backend: trimmed };
}

function StageModelPicker({ label, value, backend, models, disabled, onChange }: {
  label: string; value: string; backend: string; models: readonly PreferenceChoice[]; disabled: boolean; onChange: (value: string) => void;
}) {
  const [other, setOther] = React.useState(false);
  const [custom, setCustom] = React.useState(value);
  const anchor = React.useRef<HTMLDivElement>(null);
  useProjectSettingsDirty(other && custom !== value);
  const nonAuto = models.filter((model) => model.id !== "auto");
  const filtered = backend ? nonAuto.filter((model) => backendMatchesProvider(backend, model.provider ?? "")) : nonAuto;
  const choices: PreferenceChoice[] = [...(filtered.length > 0 ? filtered : nonAuto)];
  if (!backend) {
    choices.unshift({ id: "", label: "Default model", default: false, provider: "Default" });
  }
  if (value && !choices.some((model) => model.id === value)) {
    choices.push({ id: value, label: value, default: false, provider: "Saved model" });
  }
  const groups = [...new Set(choices.map((model) => model.provider || "Other"))].map((provider) => ({
    provider, items: choices.filter((model) => (model.provider || "Other") === provider),
  }));
  groups.push({ provider: "Custom", items: [{ id: CUSTOM_MODEL_SENTINEL, label: "Other model ID…", default: false }] });
  const selected = choices.find((model) => model.id === value) ?? null;
  return <div ref={anchor} className="w-full min-w-0 sm:w-64">
    <Combobox items={groups} value={selected} disabled={disabled} filter={(model, query) => model.id === CUSTOM_MODEL_SENTINEL || `${model.label} ${model.id}`.toLowerCase().includes(query.toLowerCase())} itemToStringLabel={(model: PreferenceChoice) => model.id ? `${model.label} ${model.id}` : model.label} isItemEqualToValue={(a, b) => a.id === b.id}
      onValueChange={(model) => {
        if (!model) return;
        if (model.id === CUSTOM_MODEL_SENTINEL) { setCustom(value); setOther(true); }
        else { onChange(model.id); setOther(false); }
      }}>
      <ComboboxTrigger render={<SelectButton size="sm" aria-label={label} />}>
        {selected ? <span className="inline-flex max-w-full items-baseline gap-2"><span className="truncate">{selected.label}</span>{selected.id && selected.label !== selected.id ? <span className="truncate font-mono text-xs text-muted-foreground">{selected.id}</span> : null}</span> : "Choose a model"}
      </ComboboxTrigger>
      <ComboboxPopup anchor={anchor} className="w-80 max-w-[calc(100vw-2rem)]">
        <ComboboxSearchInput aria-label={`Search ${label.toLowerCase()}`} placeholder="Search models…" />
        <ComboboxEmpty>No models found.</ComboboxEmpty>
        <ComboboxList>{(group: typeof groups[number]) => <ComboboxGroup key={group.provider} items={group.items}>
          <ComboboxGroupLabel>{group.provider}</ComboboxGroupLabel>
          <ComboboxCollection>{(model: PreferenceChoice) => <ComboboxItem key={model.id || "__default__"} value={model}>
            <span className="flex flex-col"><span>{model.label}</span>{model.id && model.id !== CUSTOM_MODEL_SENTINEL ? <span className="font-mono text-xs text-muted-foreground">{model.id}</span> : null}</span>
          </ComboboxItem>}</ComboboxCollection>
        </ComboboxGroup>}</ComboboxList>
      </ComboboxPopup>
    </Combobox>
    {other ? <form className="mt-2 flex items-center gap-2" onSubmit={(event) => { event.preventDefault(); if (custom.trim()) { onChange(custom.trim()); setOther(false); } }}>
      <Input autoFocus size="sm" aria-label={`${label}: other model ID`} value={custom} disabled={disabled} onChange={(event) => setCustom(event.target.value)} />
      <Button type="submit" size="xs" disabled={disabled || !custom.trim()}>Use</Button>
      <Button type="button" size="xs" variant="ghost" disabled={disabled} onClick={() => setOther(false)}>Cancel</Button>
    </form> : null}
  </div>;
}

export function ModelSelectionSettings({ projectId, canManage }: {
  readonly projectId?: string;
  readonly canManage: boolean;
}): React.ReactElement {
  const api = useAccountApi();
  const client = useClient();
  const models = client.bootstrap?.preferences?.models ?? [];
  const resource = useResource(() => api.modelSelection(projectId), [api, projectId]);
  const [draft, setDraft] = React.useState<CloudSelection | null>(null);
  const [override, setOverride] = React.useState(false);
  const [editing, setEditing] = React.useState(projectId === undefined);
  const [saved, setSaved] = React.useState<string | null>(null);
  React.useEffect(() => {
    if (resource.value === undefined) return;
    setDraft(resource.value.effective);
    setOverride(resource.value.selection !== null);
  }, [resource.value]);
  const save = useMutation(async () => {
    if (resource.value === undefined || draft === null) return;
    try {
      const next = await api.saveModelSelection({ projectId, revision: resource.value.revision, selection: projectId !== undefined && !override ? null : draft, key: newKey() });
      resource.set(next);
      setSaved(next.revision);
    } catch (cause) {
      if (cause instanceof AccountError && cause.isConflict) await resource.refresh();
      throw cause;
    }
  });
  const update = (next: CloudSelection) => { setDraft(next); setSaved(null); save.clearError(); };
  const disabled = !canManage || save.pending || (projectId !== undefined && !override);
  const dirty = resource.value !== undefined && ((projectId !== undefined && override !== (resource.value.selection !== null)) || ((projectId === undefined || override) && JSON.stringify(draft) !== JSON.stringify(resource.value.effective)));
  useProjectSettingsDirty(draft !== null && dirty);
  if (draft === null) return <SettingsSection title="Model selection" tabIndex={canManage ? undefined : 0}><p role="status" className="px-3 text-sm text-muted-foreground">{resource.error?.message ?? "Loading model selection."}</p></SettingsSection>;
  const stages = orderedStages(draft.stages ?? {});
  const configuredStageCount = Object.values(draft.stages ?? {}).filter((stage) => Boolean(stage.backend?.trim() || stage.model?.trim() || stage.effort?.trim())).length;
  const stageMissingModel = (projectId === undefined || override)
    ? stages.find(([, stage]) => Boolean(stage.backend?.trim()) && !stage.model?.trim())?.[0] ?? null
    : null;
  const summaryModels = [...new Set(Object.values(draft.stages ?? {}).map((stage) => stage.model?.trim()).filter((id): id is string => Boolean(id)))];
  return <div className="min-w-0 space-y-6">
    <SettingsSection title={projectId === undefined ? "Model selection" : "Models"} tabIndex={canManage ? undefined : 0}
      headerAction={projectId !== undefined && override && editing ? <Button size="xs" variant="ghost" onClick={() => setEditing(false)}>Collapse</Button> : null}>
      {projectId !== undefined ? <SettingsRow title="Project override" className="[&>div]:grid [&>div]:grid-cols-[minmax(0,1fr)_auto] [&>div]:items-center"
        control={<ToggleControl label="Override organization model selection" checked={override} disabled={!canManage || save.pending} onCheckedChange={(checked) => { setOverride(checked); setEditing(false); setSaved(null); save.clearError(); }} />} /> : null}
      {projectId !== undefined && !override ? <SettingsRow title="Using organization default"
        status={<span className="inline-flex items-center gap-2"><StatusDot tone="idle" />{summaryModels.map((id) => models.find((model) => model.id === id)?.label ?? id).join(" · ") || `${configuredStageCount} stages`} · automatic selection {draft.enabled ? "on" : "off"}</span>}
        control={<a href={hubPath("/settings/organization/models")} className="text-sm text-primary underline underline-offset-2">Organization models</a>} /> : null}
      {projectId !== undefined && override && !editing ? <SettingsRow title="Automatic selection"
        status={<span className="inline-flex items-center gap-2"><StatusDot tone={draft.enabled ? "ok" : "idle"} />{draft.enabled ? "On" : "Off"} · {configuredStageCount} stages</span>}
        control={<Button size="sm" variant="outline" className="w-full sm:w-auto" onClick={() => setEditing(true)}>Edit model selection</Button>} /> : null}
      {(projectId === undefined || (override && editing)) ? <SettingsRow title="Automatic selection" description="Assign a backend, model, and effort ceiling per stage. Per-issue effort still stops at each stage’s ceiling."
        control={<ToggleControl label="Automatic model selection" checked={draft.enabled ?? false} disabled={disabled} onCheckedChange={(enabled) => update({ ...draft, enabled })} />} /> : null}
    </SettingsSection>
    {(projectId === undefined || (override && editing)) ? <SettingsSection title="Stages">
      <p className="border-b border-border/50 px-3 py-2 text-xs text-muted-foreground sm:px-4">
        Assign a separate backend and model to Review for cross-model review. Setting a review backend or model enables the in-session <code className="font-mono">request_review</code> tool during implementation and uses it for independent review.
      </p>
      <Table aria-label="Stages" className="min-w-3xl" tabIndex={disabled ? 0 : undefined}>
        <TableHeader><TableRow><TableHead>Stage</TableHead><TableHead>Backend</TableHead><TableHead>Model</TableHead><TableHead>Effort ceiling</TableHead></TableRow></TableHeader>
        <TableBody>{stages.map(([name, stage]) => {
          const stageBackend = stage.backend?.trim() ?? "";
          const stageModel = stage.model?.trim() ?? "";
          return <TableRow key={name}>
            <TableCell className="font-medium whitespace-nowrap">{title(name)}</TableCell>
            <TableCell><Choice label={`${title(name)} stage backend`} value={stageBackend} options={STAGE_BACKENDS} disabled={disabled} onChange={(backend) => update({ ...draft, stages: { ...draft.stages, [name]: changeStageBackend(stage, backend, models) } })} /></TableCell>
            <TableCell><StageModelPicker label={`${title(name)} stage model`} value={stageModel} backend={stageBackend} models={models} disabled={disabled} onChange={(model) => update({ ...draft, stages: { ...draft.stages, [name]: { ...stage, model } } })} /></TableCell>
            <TableCell><EffortPicker label={`${title(name)} stage effort ceiling`} value={stage.effort ?? ""} disabled={disabled} onChange={(effort) => update({ ...draft, stages: { ...draft.stages, [name]: { ...stage, effort } } })} /></TableCell>
          </TableRow>;
        })}</TableBody>
      </Table>
    </SettingsSection> : null}
    <ControlError message={stageMissingModel ? `Choose an explicit model for ${title(stageMissingModel)} when a stage backend is set.` : save.error?.isConflict ? "These settings changed. Review the latest values and save again." : save.error?.message ?? null} />
    {saved === resource.value?.revision ? <p role="status" className="text-sm text-muted-foreground">Model selection saved.</p> : null}
    {dirty && canManage ? <div role="region" aria-label="Unsaved model selection" className="sticky bottom-3 z-10 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-border bg-card p-3 shadow-lg">
      <p role="status" className="text-sm">You have unsaved changes</p>
      <div className="flex w-full flex-col gap-2 sm:w-auto sm:flex-row">
        <Button size="sm" variant="ghost" disabled={save.pending} onClick={() => { if (resource.value) { setDraft(resource.value.effective); setOverride(resource.value.selection !== null); setSaved(null); save.clearError(); } }}>Discard</Button>
        <Button size="sm" disabled={save.pending || stageMissingModel !== null} onClick={() => void save.call()}>{save.pending ? "Saving…" : "Save changes"}</Button>
      </div>
    </div> : null}
  </div>;
}

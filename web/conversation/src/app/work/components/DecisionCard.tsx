import React from "react";

import { Badge } from "../../../components/ui/badge.tsx";
import { Button } from "../../../components/ui/button.tsx";
import { Radio, RadioGroup } from "../../../components/ui/radio-group.tsx";
import { Textarea } from "../../../components/ui/textarea.tsx";
import type { DecisionRequest } from "../../../contracts/work.ts";
import { elapsedLabel } from "../lib/format.ts";

const CUSTOM_OPTION = "__custom__";

export interface DecisionCardProps {
  readonly request?: DecisionRequest;
  readonly legacyHumanAction?: string | null;
  readonly canWrite: boolean;
  readonly saving: boolean;
  readonly now: number;
  readonly runnerName?: string | null;
  readonly onAnswer: (targetState: string, answer: string) => void;
}

function defaultSelection(request: DecisionRequest | undefined): string {
  if (request === undefined || request.options.length === 0) return CUSTOM_OPTION;
  const recommendedIndex = request.options.findIndex((option) => option.recommended === true);
  return String(recommendedIndex >= 0 ? recommendedIndex : 0);
}

export function DecisionCard(props: DecisionCardProps): React.ReactElement | null {
  const { request, legacyHumanAction, canWrite, saving, now, runnerName, onAnswer } = props;
  const hasRequest = request !== undefined && request.options.length > 0;
  const legacyText = legacyHumanAction?.trim() ?? "";

  const [selected, setSelected] = React.useState<string>(() => defaultSelection(request));
  const [customReply, setCustomReply] = React.useState("");
  const [legacyTargetState, setLegacyTargetState] = React.useState<"Rework" | "Todo">("Rework");

  const requestKey =
    request === undefined
      ? ""
      : `${request.question}|${request.requested_at ?? ""}|${request.options.map((option) => `${option.label}:${option.target_state}:${option.recommended === true ? "1" : "0"}`).join(",")}`;
  const requestRef = React.useRef(request);
  requestRef.current = request;

  React.useEffect(() => {
    setSelected(defaultSelection(requestRef.current));
    setCustomReply("");
  }, [requestKey]);

  if (!hasRequest && legacyText === "") return null;

  const isCustom = !hasRequest || selected === CUSTOM_OPTION;
  const selectedIndex = isCustom ? -1 : Number(selected);
  const selectedOption =
    hasRequest && selectedIndex >= 0 && selectedIndex < request.options.length
      ? request.options[selectedIndex]
      : undefined;

  const customTargetState: "Rework" | "Todo" =
    hasRequest && request.options.some((option) => option.target_state === "Rework")
      ? "Rework"
      : "Todo";

  const targetState = hasRequest
    ? (selectedOption?.target_state ?? customTargetState)
    : legacyTargetState;

  const answerText = isCustom
    ? customReply.trim()
    : selectedOption !== undefined
      ? `${selectedOption.label} — ${selectedOption.consequence}`
      : "";

  const canSubmit = canWrite && !saving && answerText.length > 0;

  const parkedBy =
    request?.requested_by?.display_name?.trim() ||
    runnerName?.trim() ||
    request?.requested_by?.principal_id?.trim() ||
    "";
  const relative =
    request?.requested_at !== undefined && request.requested_at !== ""
      ? elapsedLabel(request.requested_at, now)
      : "";
  const metaParts = [
    parkedBy === "" ? null : `Parked by ${parkedBy}`,
    relative === "" ? null : relative,
    request?.source_lane ? request.source_lane : null,
  ].filter((part): part is string => part !== null);

  const footerHint = hasRequest
    ? isCustom
      ? `Posts your reply and moves this item to ${targetState}.`
      : `Moves this item to ${targetState}.`
    : `Posts your reply and moves this item to ${targetState}.`;

  const handleSubmit = (event: React.FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!canSubmit) return;
    onAnswer(targetState, answerText);
  };

  return (
    <section
      aria-label="Decision required"
      data-testid="decision-card"
      className="rounded-xl border border-border bg-card px-5 py-4"
    >
      <form onSubmit={handleSubmit} className="flex flex-col gap-3.5">
        <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
          <div className="flex items-center gap-2">
            <span aria-hidden="true" className="size-2 shrink-0 rounded-full bg-warning" />
            <span className="font-medium text-3xs text-muted-foreground uppercase tracking-wider">
              Needs your decision
            </span>
          </div>
          {metaParts.length > 0 ? (
            <p className="text-muted-foreground text-xs">{metaParts.join(" · ")}</p>
          ) : null}
        </div>

        {hasRequest ? (
          <>
            <p className="text-muted-foreground text-sm" data-testid="decision-summary">
              {request.summary}
            </p>
            <h2 className="font-medium text-base text-foreground leading-snug" data-testid="decision-question">
              {request.question}
            </h2>

            <RadioGroup
              value={selected}
              onValueChange={(value) => setSelected(String(value))}
              aria-label="Decision options"
              className="gap-0 divide-y divide-border overflow-hidden rounded-lg border border-border"
            >
              {request.options.map((option, index) => {
                const value = String(index);
                const id = `decision-option-${index}`;
                const hintId = `decision-option-${index}-consequence`;
                return (
                  <label
                    key={`${option.label}-${index}`}
                    htmlFor={id}
                    data-testid={`decision-option-${index}`}
                    className="flex cursor-pointer items-start gap-3 px-3.5 py-3 transition-colors hover:bg-muted/40"
                  >
                    <Radio
                      id={id}
                      value={value}
                      disabled={!canWrite || saving}
                      aria-describedby={hintId}
                      className="mt-0.5"
                    />
                    <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                      <span className="flex flex-wrap items-center gap-2">
                        <span className="font-medium text-foreground text-sm">{option.label}</span>
                        {option.recommended ? (
                          <Badge variant="info" size="sm" data-testid="decision-recommended-badge">
                            Recommended
                          </Badge>
                        ) : null}
                      </span>
                      <span id={hintId} className="text-muted-foreground text-xs">
                        {option.consequence}
                      </span>
                    </span>
                  </label>
                );
              })}

              {request.custom_allowed ? (
                <div className="flex flex-col gap-2.5 px-3.5 py-3">
                  <label
                    htmlFor="decision-option-custom"
                    data-testid="decision-option-custom"
                    className="flex cursor-pointer items-start gap-3"
                  >
                    <Radio
                      id="decision-option-custom"
                      value={CUSTOM_OPTION}
                      disabled={!canWrite || saving}
                      className="mt-0.5"
                    />
                    <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                      <span className="font-medium text-foreground text-sm">Something else</span>
                      <span className="text-muted-foreground text-xs">
                        Write a custom direction for the runner.
                      </span>
                    </span>
                  </label>
                  {isCustom ? (
                    <div className="pl-7">
                      <Textarea
                        size="sm"
                        aria-label="Custom decision answer"
                        data-testid="decision-custom-input"
                        placeholder="Tell the runner how to proceed…"
                        value={customReply}
                        disabled={!canWrite || saving}
                        onChange={(event) => setCustomReply(event.target.value)}
                      />
                    </div>
                  ) : null}
                </div>
              ) : null}
            </RadioGroup>
          </>
        ) : (
          <>
            <h2 className="font-medium text-base text-foreground leading-snug" data-testid="decision-legacy-question">
              {legacyText}
            </h2>
            <Textarea
              size="sm"
              aria-label="Decision answer"
              data-testid="decision-legacy-input"
              placeholder="Write your answer to resume work…"
              value={customReply}
              disabled={!canWrite || saving}
              onChange={(event) => setCustomReply(event.target.value)}
            />
            <RadioGroup
              value={legacyTargetState}
              onValueChange={(value) => setLegacyTargetState(value === "Todo" ? "Todo" : "Rework")}
              aria-label="Target lane"
              className="flex-row gap-4"
            >
              <label className="flex cursor-pointer items-center gap-2 text-sm">
                <Radio value="Rework" disabled={!canWrite || saving} />
                <span>Resume in Rework</span>
              </label>
              <label className="flex cursor-pointer items-center gap-2 text-sm">
                <Radio value="Todo" disabled={!canWrite || saving} />
                <span>Return to Todo</span>
              </label>
            </RadioGroup>
          </>
        )}

        <div className="flex flex-wrap items-center justify-between gap-3 pt-1">
          <p className="text-muted-foreground text-xs" data-testid="decision-footer-hint">
            {footerHint}
          </p>
          <Button
            type="submit"
            size="sm"
            disabled={!canSubmit}
            data-testid="decision-submit"
          >
            {saving ? "Answering…" : "Answer"}
          </Button>
        </div>
      </form>
    </section>
  );
}

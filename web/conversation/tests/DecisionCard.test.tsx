// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { DecisionRequest } from "../src/contracts/work.ts";
import { DecisionCard } from "../src/app/work/components/DecisionCard.tsx";

afterEach(() => {
  cleanup();
});

const sampleRequest: DecisionRequest = {
  summary: "Implementation is staged; awaiting service naming confirmation.",
  question: "Which service naming convention should we use?",
  custom_allowed: true,
  requested_by: {
    kind: "runner",
    principal_id: "runner_1",
    display_name: "example-runner",
  },
  requested_at: "2026-12-15T05:00:00Z",
  source_lane: "In Progress",
  options: [
    {
      label: "Use example-api",
      consequence: "Resumes implementation in Rework using example-api.",
      target_state: "Rework",
      recommended: true,
    },
    {
      label: "Keep legacy-api",
      consequence: "Returns the issue to Todo with legacy-api scope.",
      target_state: "Todo",
    },
  ],
};

describe("DecisionCard", () => {
  it("preselects the recommended option and submits its target state and answer", () => {
    const onAnswer = vi.fn();
    render(
      <DecisionCard
        request={sampleRequest}
        canWrite
        saving={false}
        now={Date.parse("2026-12-15T05:05:00Z")}
        onAnswer={onAnswer}
      />,
    );

    expect(screen.getByTestId("decision-summary").textContent).toBe(sampleRequest.summary);
    expect(screen.getByTestId("decision-question").textContent).toBe(sampleRequest.question);
    expect(screen.getByTestId("decision-recommended-badge").textContent).toBe("Recommended");

    fireEvent.click(screen.getByTestId("decision-submit"));

    expect(onAnswer).toHaveBeenCalledTimes(1);
    expect(onAnswer).toHaveBeenCalledWith(
      "Rework",
      "Use example-api — Resumes implementation in Rework using example-api.",
    );
  });

  it("allows choosing a custom reply through Something else", () => {
    const onAnswer = vi.fn();
    render(
      <DecisionCard
        request={sampleRequest}
        canWrite
        saving={false}
        now={Date.parse("2026-12-15T05:05:00Z")}
        onAnswer={onAnswer}
      />,
    );

    fireEvent.click(screen.getByTestId("decision-option-custom"));
    const submit = screen.getByTestId("decision-submit") as HTMLButtonElement;
    expect(submit.disabled).toBe(true);

    const textarea = screen.getByTestId("decision-custom-input");
    fireEvent.change(textarea, { target: { value: "Use example-v2 instead." } });
    expect(submit.disabled).toBe(false);

    fireEvent.click(submit);

    expect(onAnswer).toHaveBeenCalledTimes(1);
    expect(onAnswer).toHaveBeenCalledWith("Rework", "Use example-v2 instead.");
  });

  it("renders legacy fallback for older typed human_action items without a decision request", () => {
    const onAnswer = vi.fn();
    render(
      <DecisionCard
        legacyHumanAction="Approve the schema change before resuming."
        canWrite
        saving={false}
        now={Date.parse("2026-12-15T05:05:00Z")}
        onAnswer={onAnswer}
      />,
    );

    expect(screen.getByTestId("decision-legacy-question").textContent).toBe(
      "Approve the schema change before resuming.",
    );
    const submit = screen.getByTestId("decision-submit") as HTMLButtonElement;
    expect(submit.disabled).toBe(true);

    fireEvent.change(screen.getByTestId("decision-legacy-input"), {
      target: { value: "Approved — proceed with the migration." },
    });
    fireEvent.click(screen.getByText("Return to Todo"));
    fireEvent.click(submit);

    expect(onAnswer).toHaveBeenCalledTimes(1);
    expect(onAnswer).toHaveBeenCalledWith("Todo", "Approved — proceed with the migration.");
  });

  it("disables submission when viewer cannot write", () => {
    const onAnswer = vi.fn();
    render(
      <DecisionCard
        request={sampleRequest}
        canWrite={false}
        saving={false}
        now={Date.parse("2026-12-15T05:05:00Z")}
        onAnswer={onAnswer}
      />,
    );

    const submit = screen.getByTestId("decision-submit") as HTMLButtonElement;
    expect(submit.disabled).toBe(true);
    fireEvent.click(submit);
    expect(onAnswer).not.toHaveBeenCalled();
  });

  it("preserves selection and custom reply across equivalent request refreshes", () => {
    const onAnswer = vi.fn();
    const { rerender } = render(
      <DecisionCard
        request={sampleRequest}
        canWrite
        saving={false}
        now={Date.parse("2026-12-15T05:05:00Z")}
        onAnswer={onAnswer}
      />,
    );

    fireEvent.click(screen.getByTestId("decision-option-custom"));
    fireEvent.change(screen.getByTestId("decision-custom-input"), {
      target: { value: "Keep typing through refresh" },
    });

    rerender(
      <DecisionCard
        request={{ ...sampleRequest, options: sampleRequest.options.map((opt) => ({ ...opt })) }}
        canWrite
        saving={false}
        now={Date.parse("2026-12-15T05:06:00Z")}
        onAnswer={onAnswer}
      />,
    );

    expect((screen.getByTestId("decision-custom-input") as HTMLTextAreaElement).value).toBe(
      "Keep typing through refresh",
    );
  });
});

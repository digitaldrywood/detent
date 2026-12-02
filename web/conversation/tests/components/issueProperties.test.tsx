// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { IssueProperties } from "../../src/app/work/components/IssueProperties.tsx";
import type { WorkItemView } from "../../src/app/work/lib/model.ts";

afterEach(cleanup);

const noop = () => {};

function renderProperties(canWrite: boolean) {
  const item = { state: "Todo", priority: "High", labels: [], assignees: [], blockedBy: [], attempt: null, change: null, effort: null, epic: null } as unknown as WorkItemView;
  render(
    <IssueProperties
      item={item}
      states={[{ name: "Todo", category: "unstarted" }, { name: "Done", category: "completed" }]}
      moves={["Done"]}
      laneCategory="unstarted"
      onMove={noop}
      onPriority={noop}
      onLabels={noop}
      labelCatalogue={[]}
      onAssignees={noop}
      members={[]}
      viewer={null}
      onInvite={null}
      inviteReason="Only owners can invite."
      canWrite={canWrite}
      saving={false}
      runner={null}
      attempts=""
      related={[]}
      relatedCandidates={[]}
      onAddRelated={noop}
      onOpenPullRequest={null}
    />,
  );
}

describe("IssueProperties for a reader who cannot write", () => {
  it("shows the state and priority as text with no picker", () => {
    renderProperties(false);
    expect(screen.getByTestId("issue-state-pill").textContent).toBe("Todo");
    expect(screen.getByTestId("issue-priority").textContent).toBe("High");
    expect(screen.queryByTestId("state-menu")).toBeNull();
    expect(screen.queryByTestId("priority-menu")).toBeNull();
  });

  it("offers the pickers to a writer", () => {
    renderProperties(true);
    expect(screen.getByTestId("state-menu")).toBeTruthy();
    expect(screen.getByTestId("priority-menu")).toBeTruthy();
  });
});

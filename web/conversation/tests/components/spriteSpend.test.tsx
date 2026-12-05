// @vitest-environment jsdom
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it } from "vitest";

import { SpriteSpendPanel } from "../../src/app/reports/SpriteSpendPanel.tsx";
import type { BootstrapProject } from "../../src/contracts/index.ts";
import type { SpriteSpendReport } from "../../src/contracts/usage.ts";

afterEach(() => {
  cleanup();
});

const PROJECTS: readonly BootstrapProject[] = [
  { id: "prj_alpha", name: "example-org/alpha", profile: "native", can_write: true } as BootstrapProject,
  { id: "prj_beta", name: "example-org/beta", profile: "native", can_write: true } as BootstrapProject,
];

function makeReport(overrides?: Partial<SpriteSpendReport>): SpriteSpendReport {
  return {
    organization_id: "org_example",
    scope: "organization",
    timezone: "UTC",
    generated_at: "2026-03-18T14:30:00Z",
    configured_sprites: 2,
    windows: [
      {
        window: "24h",
        granularity: "hour",
        period: { from: "2026-03-17T15:00:00Z", to: "2026-03-18T15:00:00Z" },
        currency: "USD",
        coverage: "complete",
        unavailable: [],
        has_data: true,
        known_micros: 12_500_000,
        estimated_micros: 2_500_000,
        billed_micros: 10_000_000,
        unknown_observations: 0,
        stale_observations: 0,
        source_count: 8,
        gap_count: 0,
        by_project: [
          { project_id: "prj_alpha", known_micros: 7_500_000, estimated_micros: 2_500_000, billed_micros: 5_000_000, unknown_observations: 0, stale_observations: 0 },
          { project_id: "prj_beta", known_micros: 5_000_000, estimated_micros: null, billed_micros: 5_000_000, unknown_observations: 0, stale_observations: 0 },
        ],
        buckets: [
          { from: "2026-03-18T12:00:00Z", to: "2026-03-18T13:00:00Z", known_micros: 5_000_000, estimated_micros: null, billed_micros: 5_000_000, unknown_observations: 0, stale_observations: 0 },
          { from: "2026-03-18T13:00:00Z", to: "2026-03-18T14:00:00Z", known_micros: 7_500_000, estimated_micros: 2_500_000, billed_micros: 5_000_000, unknown_observations: 0, stale_observations: 0 },
        ],
      },
      {
        window: "7d",
        granularity: "day",
        period: { from: "2026-03-12T00:00:00Z", to: "2026-03-19T00:00:00Z" },
        currency: "USD",
        coverage: "partial",
        unavailable: ["sprite_coverage_gaps"],
        has_data: true,
        known_micros: 48_000_000,
        estimated_micros: 48_000_000,
        billed_micros: null,
        unknown_observations: 0,
        stale_observations: 0,
        source_count: 14,
        gap_count: 2,
        by_project: [
          { project_id: "prj_alpha", known_micros: 30_000_000, estimated_micros: 30_000_000, billed_micros: null, unknown_observations: 0, stale_observations: 0 },
          { project_id: "prj_beta", known_micros: 18_000_000, estimated_micros: 18_000_000, billed_micros: null, unknown_observations: 0, stale_observations: 0 },
        ],
        buckets: [
          { from: "2026-03-17T00:00:00Z", to: "2026-03-18T00:00:00Z", known_micros: 20_000_000, estimated_micros: 20_000_000, billed_micros: null, unknown_observations: 0, stale_observations: 0 },
          { from: "2026-03-18T00:00:00Z", to: "2026-03-19T00:00:00Z", known_micros: 28_000_000, estimated_micros: 28_000_000, billed_micros: null, unknown_observations: 0, stale_observations: 0 },
        ],
      },
      {
        window: "30d",
        granularity: "day",
        period: { from: "2026-02-17T00:00:00Z", to: "2026-03-19T00:00:00Z" },
        currency: "USD",
        coverage: "complete",
        unavailable: [],
        has_data: true,
        known_micros: 182_000_000,
        estimated_micros: null,
        billed_micros: 182_000_000,
        unknown_observations: 0,
        stale_observations: 0,
        source_count: 60,
        gap_count: 0,
        by_project: [
          { project_id: "prj_alpha", known_micros: 112_000_000, estimated_micros: null, billed_micros: 112_000_000, unknown_observations: 0, stale_observations: 0 },
          { project_id: "prj_beta", known_micros: 70_000_000, estimated_micros: null, billed_micros: 70_000_000, unknown_observations: 0, stale_observations: 0 },
        ],
        buckets: [
          { from: "2026-03-18T00:00:00Z", to: "2026-03-19T00:00:00Z", known_micros: 182_000_000, estimated_micros: null, billed_micros: 182_000_000, unknown_observations: 0, stale_observations: 0 },
        ],
      },
      {
        window: "12w",
        granularity: "week",
        period: { from: "2025-12-29T00:00:00Z", to: "2026-03-23T00:00:00Z" },
        currency: "USD",
        coverage: "complete",
        unavailable: [],
        has_data: true,
        known_micros: 520_000_000,
        estimated_micros: null,
        billed_micros: 520_000_000,
        unknown_observations: 0,
        stale_observations: 0,
        source_count: 240,
        gap_count: 0,
        by_project: [
          { project_id: "prj_alpha", known_micros: 320_000_000, estimated_micros: null, billed_micros: 320_000_000, unknown_observations: 0, stale_observations: 0 },
          { project_id: "prj_beta", known_micros: 200_000_000, estimated_micros: null, billed_micros: 200_000_000, unknown_observations: 0, stale_observations: 0 },
        ],
        buckets: [
          { from: "2026-03-16T00:00:00Z", to: "2026-03-23T00:00:00Z", known_micros: 520_000_000, estimated_micros: null, billed_micros: 520_000_000, unknown_observations: 0, stale_observations: 0 },
        ],
      },
    ],
    ...overrides,
  };
}

describe("SpriteSpendPanel", () => {
  it("renders hourly, daily, and weekly summary tiles and switches windows", async () => {
    const user = userEvent.setup();
    render(<SpriteSpendPanel report={makeReport()} projects={PROJECTS} />);

    const summary = screen.getByRole("region", { name: "Sprite spend summary" });
    expect(within(summary).getByText("$12.50")).toBeTruthy();
    expect(within(summary).getByText("$48.00")).toBeTruthy();
    expect(within(summary).getByText("$182.00")).toBeTruthy();
    expect(within(summary).getByText("$520.00")).toBeTruthy();

    expect(screen.getByText("Complete coverage")).toBeTruthy();
    expect(screen.getByRole("table", { name: "Sprite spend by project" })).toBeTruthy();
    expect(screen.getByText("example-org/alpha")).toBeTruthy();
    expect(screen.getByText("example-org/beta")).toBeTruthy();
    expect(screen.getByText(/Project totals are a breakdown of organization totals/)).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "Daily (7d)" }));
    expect(screen.getByText("Partial coverage")).toBeTruthy();
    expect(screen.getByText(/Partial coverage \(2 coverage gaps\)/)).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "Weekly (12w)" }));
    expect(screen.getByText("Complete coverage")).toBeTruthy();
    expect(screen.getAllByText("$320.00").length).toBeGreaterThan(0);
  });

  it("renders clear empty state when no Sprites or usage exist", () => {
    const emptyReport = makeReport({
      configured_sprites: 0,
      windows: [
        {
          window: "24h",
          granularity: "hour",
          period: { from: "2026-03-17T15:00:00Z", to: "2026-03-18T15:00:00Z" },
          currency: "USD",
          coverage: "unknown",
          unavailable: ["no_sprite_usage_recorded"],
          has_data: false,
          known_micros: null,
          estimated_micros: null,
          billed_micros: null,
          unknown_observations: 0,
          stale_observations: 0,
          source_count: 0,
          gap_count: 0,
          by_project: [],
          buckets: [],
        },
      ],
    });
    render(<SpriteSpendPanel report={emptyReport} projects={PROJECTS} />);
    expect(screen.getByText("No data")).toBeTruthy();
    expect(screen.getByText(/No Sprite usage recorded yet\./)).toBeTruthy();
    expect(screen.queryByRole("table", { name: "Sprite spend by project" })).toBeNull();
  });

  it("renders awaiting-import state when Sprites are configured but no usage is recorded", () => {
    const awaitingReport = makeReport({
      scope: "project",
      project_id: "prj_alpha",
      configured_sprites: 1,
      windows: [
        {
          window: "24h",
          granularity: "hour",
          period: { from: "2026-03-17T15:00:00Z", to: "2026-03-18T15:00:00Z" },
          currency: "USD",
          coverage: "unknown",
          unavailable: ["sprite_usage_missing"],
          has_data: false,
          known_micros: null,
          estimated_micros: null,
          billed_micros: null,
          unknown_observations: 0,
          stale_observations: 0,
          source_count: 0,
          gap_count: 4,
          by_project: [],
          buckets: [],
        },
      ],
    });
    render(<SpriteSpendPanel report={awaitingReport} projects={PROJECTS} />);
    expect(screen.getByText(/Sprites are configured, but no Sprite usage records have been imported for this window yet\./)).toBeTruthy();
  });
});

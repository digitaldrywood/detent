// @vitest-environment jsdom
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { ReportsView } from "../../src/app/reports/ReportsPage.tsx";
import { parseReportsSearch } from "../../src/app/reports/model.ts";
import { SpriteSpendPanel } from "../../src/app/reports/SpriteSpendPanel.tsx";
import { UsageView } from "../../src/app/usage/UsagePage.tsx";
import { toMergedUsage } from "../../src/app/usage/adapter.ts";
import type { BootstrapProject } from "../../src/contracts/index.ts";
import { decodeUsageReport, type SpriteSpendReport } from "../../src/contracts/usage.ts";
import dailyFixture from "../../src/contracts/fixtures/usage-30d.json";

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
    expect(screen.getByText("no Sprite usage recorded")).toBeTruthy();
    expect(screen.getByText(/No Sprite usage recorded yet\./)).toBeTruthy();
    expect(screen.queryByRole("table", { name: "Sprite spend by project" })).toBeNull();
  });

  it("distinguishes recorded usage with unknown cost from an empty window", () => {
    const unpricedReport = makeReport({
      windows: [
        {
          window: "24h",
          granularity: "hour",
          period: { from: "2026-03-17T14:30:00Z", to: "2026-03-18T14:30:00Z" },
          currency: "USD",
          coverage: "partial",
          unavailable: ["unknown_cost_observations"],
          has_data: true,
          known_micros: null,
          estimated_micros: null,
          billed_micros: null,
          unknown_observations: 2,
          stale_observations: 0,
          source_count: 2,
          gap_count: 0,
          by_project: [
            { project_id: "prj_alpha", known_micros: null, estimated_micros: null, billed_micros: null, unknown_observations: 2, stale_observations: 0 },
          ],
          buckets: [
            { from: "2026-03-18T13:30:00Z", to: "2026-03-18T14:30:00Z", known_micros: null, estimated_micros: null, billed_micros: null, unknown_observations: 2, stale_observations: 0 },
          ],
        },
        {
          window: "7d",
          granularity: "day",
          period: { from: "2026-03-11T14:30:00Z", to: "2026-03-18T14:30:00Z" },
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
    render(<SpriteSpendPanel report={unpricedReport} projects={PROJECTS} />);

    const summary = screen.getByRole("region", { name: "Sprite spend summary" });
    expect(within(summary).getByText("cost unknown")).toBeTruthy();
    expect(within(summary).getByText("no Sprite usage recorded")).toBeTruthy();
    expect(screen.getByText("Partial coverage")).toBeTruthy();
    expect(screen.getByText(/Partial coverage \(2 unknown\)/)).toBeTruthy();
    expect(screen.queryByText(/No Sprite usage recorded yet\./)).toBeNull();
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

  it("renders unavailable state when backend reports unavailable or report is null", () => {
    const unavailableReport = makeReport({
      windows: [
        {
          window: "24h",
          granularity: "hour",
          period: { from: "2026-03-17T15:00:00Z", to: "2026-03-18T15:00:00Z" },
          currency: "USD",
          coverage: "unknown",
          unavailable: ["sprite_spend_unavailable"],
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
    const { rerender } = render(<SpriteSpendPanel report={unavailableReport} projects={PROJECTS} />);
    expect(screen.getByText("Unavailable")).toBeTruthy();
    expect(screen.getByText(/Sprite spend is temporarily unavailable\./)).toBeTruthy();

    rerender(<SpriteSpendPanel report={null} unavailableMessage="Sprite spend is temporarily unavailable." projects={PROJECTS} />);
    expect(screen.getByText("Unavailable")).toBeTruthy();
    expect(screen.getByText(/Sprite spend is temporarily unavailable\./)).toBeTruthy();

    const overflowReport = makeReport({
      windows: [
        {
          window: "12w",
          granularity: "week",
          period: { from: "2025-12-29T00:00:00Z", to: "2026-03-23T00:00:00Z" },
          currency: "USD",
          coverage: "unknown",
          unavailable: ["sprite_population_exceeded"],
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
    rerender(<SpriteSpendPanel report={overflowReport} projects={PROJECTS} />);
    expect(screen.getByText("exceeds read limit")).toBeTruthy();
    expect(screen.getByText(/observation volume exceeds the read limit\./)).toBeTruthy();
  });

  it("marks unknown-cost buckets as unknown in the chart readout instead of $0", async () => {
    const user = userEvent.setup();
    const report = makeReport({
      windows: [
        {
          ...makeReport().windows[0]!,
          coverage: "partial",
          unavailable: ["unknown_cost_observations"],
          unknown_observations: 1,
          buckets: [
            { from: "2026-03-18T12:00:00Z", to: "2026-03-18T13:00:00Z", known_micros: null, estimated_micros: null, billed_micros: null, unknown_observations: 1, stale_observations: 0 },
            { from: "2026-03-18T13:00:00Z", to: "2026-03-18T14:00:00Z", known_micros: 7_500_000, estimated_micros: 2_500_000, billed_micros: 5_000_000, unknown_observations: 0, stale_observations: 0 },
          ],
        },
      ],
    });
    render(<SpriteSpendPanel report={report} projects={PROJECTS} />);

    const chart = screen.getByRole("img", { name: "Sprite spend per hour (24h)" });
    chart.focus();
    await user.keyboard("{ArrowRight}");

    const readout = screen.getByRole("status");
    expect(within(readout).getByText("Unknown cost")).toBeTruthy();
    expect(within(readout).getByText("—")).toBeTruthy();
    expect(within(readout).queryByText("$0.00")).toBeNull();
  });

  it("mounts inside UsageView with resolved project names on cost metric only", () => {
    const merged = { ...toMergedUsage(decodeUsageReport(dailyFixture)), spriteSpend: makeReport() };
    const onPreferencesChange = vi.fn();
    const onRefresh = vi.fn(async () => undefined);
    const { rerender } = render(
      <UsageView
        merged={merged}
        isPending={false}
        errorMessage={null}
        scope="Example org"
        projects={PROJECTS}
        preferences={{ metric: "cost", windowDays: 30 }}
        onPreferencesChange={onPreferencesChange}
        onRefresh={onRefresh}
      />,
    );

    const panel = screen.getByTestId("sprite-spend-panel");
    expect(within(panel).getByText("example-org/alpha")).toBeTruthy();
    expect(within(panel).getByText("example-org/beta")).toBeTruthy();
    expect(within(panel).queryByText("prj_alpha")).toBeNull();

    rerender(
      <UsageView
        merged={merged}
        isPending={false}
        errorMessage={null}
        scope="Example org"
        projects={PROJECTS}
        preferences={{ metric: "tokens", windowDays: 30 }}
        onPreferencesChange={onPreferencesChange}
        onRefresh={onRefresh}
      />,
    );
    expect(screen.queryByTestId("sprite-spend-panel")).toBeNull();
  });

  it("mounts inside ReportsView on overview and cost tabs and shows unavailable state on error", () => {
    const onNavigate = vi.fn();
    const onRefresh = vi.fn();
    const { rerender } = render(
      <ReportsView
        report={null}
        spriteSpend={makeReport()}
        orgScope
        pending={false}
        refreshing={false}
        error={null}
        projects={PROJECTS}
        project={null}
        tab="overview"
        search={parseReportsSearch({})}
        onNavigate={onNavigate}
        onRefresh={onRefresh}
      />,
    );

    expect(screen.getByTestId("sprite-spend-panel")).toBeTruthy();
    expect(within(screen.getByTestId("sprite-spend-panel")).getByText("example-org/alpha")).toBeTruthy();

    rerender(
      <ReportsView
        report={null}
        spriteSpend={makeReport()}
        orgScope
        pending={false}
        refreshing={false}
        error={null}
        projects={PROJECTS}
        project={null}
        tab="overview"
        search={parseReportsSearch({ projects: ["prj_alpha", "prj_beta"] })}
        onNavigate={onNavigate}
        onRefresh={onRefresh}
      />,
    );
    expect(screen.getByText(/Organization-wide totals \(not filtered by multi-project selection\)\./)).toBeTruthy();

    rerender(
      <ReportsView
        report={null}
        spriteSpend={null}
        spriteSpendError
        orgScope
        pending={false}
        refreshing={false}
        error={null}
        projects={PROJECTS}
        project={null}
        tab="cost"
        search={parseReportsSearch({})}
        onNavigate={onNavigate}
        onRefresh={onRefresh}
      />,
    );

    expect(screen.getByTestId("sprite-spend-panel")).toBeTruthy();
    expect(screen.getByText(/Sprite spend is temporarily unavailable\./)).toBeTruthy();
  });
});

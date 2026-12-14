// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  projectStreamStatus,
  subscribeProjectEvents,
  subscribeProjectStreamStatus,
} from "../src/app/work/lib/projectEvents.ts";
import * as disk from "../src/app/work/lib/boardDisk.ts";
import { clearBoardCache, getBoardRead } from "../src/app/work/lib/boardStore.ts";
import { LIVE_DELTA_WINDOW_MS } from "../src/app/work/lib/liveBoard.ts";
import { DEFAULT_VIEW_STATE } from "../src/app/work/lib/viewState.ts";
import { makeWorkHttp } from "../src/app/work/lib/workHttp.ts";
import { isLive } from "../src/app/work/lib/model.ts";
import { workPaginationFixture } from "./workPaginationFixture.ts";

class Source extends EventTarget {
  static instances: Source[] = [];
  readyState = 0;
  close = vi.fn(() => { this.readyState = 2; });
  constructor(readonly url: string) { super(); Source.instances.push(this); }
  emit(type: string, data = "{}", id = "") {
    this.dispatchEvent(new MessageEvent(type, { data, lastEventId: id }));
  }
}
const stops: (() => void)[] = [];
beforeEach(() => { vi.useFakeTimers(); Source.instances = []; vi.stubGlobal("EventSource", Source); });
afterEach(() => { stops.splice(0).forEach((stop) => stop()); vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers(); });
const http = () => ({ eventsUrl: (id: string) => `/projects/${id}/events` });

const boardRequest = (input: string) => new URL(input, "http://fixture.test").pathname.endsWith("/work-board");

it.each(["null arrays", "unavailable"])("bounds board snapshot requests after %s and buffered event batches", async (failure) => {
  vi.spyOn(Math, "random").mockReturnValue(0);
  vi.spyOn(disk, "readBoardDisk").mockResolvedValue(null);
  vi.spyOn(disk, "updateBoardDisk").mockResolvedValue();
  const fixture = workPaginationFixture();
  await fixture.control();
  const pending: { resolve: (response: Response) => void; url: string }[] = [];
  const client = makeWorkHttp({ ...fixture.client.http, fetch: (input, init) => {
    if (!boardRequest(input)) return fixture.fetch(input, init);
    return new Promise<Response>((resolve) => pending.push({ resolve, url: input }));
  } });
  const counts = vi.spyOn(client, "getBoardCounts");
  const projects = vi.spyOn(client, "getProject");
  const read = getBoardRead(fixture.client, client, "proj_alpha", { ...DEFAULT_VIEW_STATE, lanes: ["Todo"] });
  const stop = read.subscribe(() => {});
  stops.push(stop);
  let sequence = 0;
  const batch = () => {
    for (const type of ["work_item", "board", "lane"]) {
      sequence++;
      Source.instances[0]!.emit(type, JSON.stringify({ entity_id: "wi_example", entity_revision: sequence }), String(sequence));
    }
    sequence++;
    Source.instances[0]!.emit("activity", JSON.stringify({ sequence, gap: true, deltas: [] }), String(sequence));
  };
  let valid: Record<string, unknown> = {};
  try {
    read.start();
    Source.instances[0]!.emit("open");
    await vi.advanceTimersByTimeAsync(0);
    expect(pending).toHaveLength(1);
    valid = await (await fixture.fetch(pending[0]!.url)).json();
    for (const entry of valid.projects as { sequence: number }[]) entry.sequence = 1000;
    const invalid = structuredClone(valid);
    (invalid.projects as { project: { states: unknown } }[])[0]!.project.states = null;
    const failedResponse = () => failure === "null arrays"
      ? Response.json(invalid)
      : Response.json({ code: "service_unavailable", message: "Temporary fixture failure" }, { status: 503 });
    for (const [attempt, delay] of [500, 1000, 2000, 4000, 8000].entries()) {
      batch();
      pending[attempt]!.resolve(failedResponse());
      await vi.advanceTimersByTimeAsync(0);
      expect(pending).toHaveLength(attempt + 1);
      expect(read.snapshot().error).toContain(failure === "null arrays" ? "unexpected payload" : "Temporary fixture failure");
      for (let eventBatch = 0; eventBatch < 10; eventBatch++) batch();
      await vi.advanceTimersByTimeAsync(delay - 1);
      expect(pending).toHaveLength(attempt + 1);
      await vi.advanceTimersByTimeAsync(1);
      expect(pending).toHaveLength(attempt + 2);
    }
    batch();
    pending[5]!.resolve(failedResponse());
    await vi.advanceTimersByTimeAsync(2500);
    expect(pending).toHaveLength(6);
    expect(read.snapshot().error).not.toBeNull();
    await vi.advanceTimersByTimeAsync(12_499);
    expect(pending).toHaveLength(6);
    await vi.advanceTimersByTimeAsync(1);
    expect(pending).toHaveLength(7);
    batch();
    pending[6]!.resolve(Response.json(valid));
    await vi.advanceTimersByTimeAsync(0);
    expect(read.snapshot().error).toBeNull();
    expect(read.snapshot().resolved).toBe(true);
    expect(read.snapshot().items.length).toBeGreaterThan(0);
    await vi.advanceTimersByTimeAsync(18_000);
    expect(pending).toHaveLength(7);
    expect(counts).not.toHaveBeenCalled();
    expect(projects).not.toHaveBeenCalled();
    sequence = 1000;
    batch();
    await vi.advanceTimersByTimeAsync(0);
    expect(pending).toHaveLength(8);
    expect(new URL(pending[7]!.url, "http://fixture.test").searchParams.has("item")).toBe(false);
    pending[7]!.resolve(failedResponse());
    await vi.advanceTimersByTimeAsync(0);
    batch();
    await vi.advanceTimersByTimeAsync(499);
    expect(pending).toHaveLength(8);
    stop();
    await vi.advanceTimersByTimeAsync(1);
    expect(pending).toHaveLength(9);
    expect(Source.instances[0]!.close).not.toHaveBeenCalled();
    clearBoardCache();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(pending).toHaveLength(9);
    expect(Source.instances).toHaveLength(1);
    expect(Source.instances[0]!.close).toHaveBeenCalledOnce();
    expect(vi.getTimerCount()).toBe(0);
  } finally {
    stop();
    clearBoardCache();
    for (const request of pending) request.resolve(Response.json(valid ?? {}));
    await vi.advanceTimersByTimeAsync(0);
  }
});

type BoardBody = { projects: { project: { project_id: string }; projection_pending: boolean; work?: Record<string, unknown> }[]; cards: unknown[] };

function boardWork(shipped: number, running: number) {
  return { items: [], lanes: [{ state: "In Progress", total: 4, running }], truncated: false, as_of: "2026-11-06T12:00:00Z", completed: shipped, cancelled: 0,
    shipped_windows: [{ window: "1h", shipped: 0, cancelled: 0 }, { window: "24h", shipped, cancelled: 0 }, { window: "7d", shipped, cancelled: 0 }] };
}

it("keeps fresh projects and their counters while one project's projection is pending, then retries it on its next event", async () => {
  vi.spyOn(Math, "random").mockReturnValue(0);
  vi.spyOn(disk, "readBoardDisk").mockResolvedValue(null);
  vi.spyOn(disk, "updateBoardDisk").mockResolvedValue();
  const fixture = workPaginationFixture([{ id: "proj_alpha", name: "alpha" }, { id: "proj_beta", name: "beta" }, { id: "proj_gamma", name: "gamma" }]);
  await fixture.control();
  const facts: Record<string, { shipped: number; running: number }> = { proj_alpha: { shipped: 2, running: 1 }, proj_beta: { shipped: 5, running: 4 }, proj_gamma: { shipped: 3, running: 2 } };
  let pending = true;
  const reads: URL[] = [];
  const client = makeWorkHttp({ ...fixture.client.http, fetch: async (input, init) => {
    const response = await fixture.fetch(input, init);
    if (!boardRequest(input)) return response;
    reads.push(new URL(input, "http://fixture.test"));
    const body = await response.json() as BoardBody;
    for (const entry of body.projects) {
      const { shipped, running } = facts[entry.project.project_id]!;
      entry.work = boardWork(shipped, running);
      if (pending && entry.project.project_id === "proj_beta") {
        entry.projection_pending = true;
        delete entry.work;
      }
    }
    return Response.json(body);
  } });
  const read = getBoardRead(fixture.client, client, null, DEFAULT_VIEW_STATE);
  const stop = read.subscribe(() => {});
  stops.push(stop);
  const projectsOf = () => new Set(read.snapshot().items.map((item) => item.projectId));
  const stream = (id: string) => Source.instances.find((source) => source.url.includes(`/projects/${id}/`))!;
  try {
    read.start();
    for (const source of Source.instances) source.emit("open");
    await vi.advanceTimersByTimeAsync(0);
    expect(reads).toHaveLength(1);
    expect(reads[0]!.searchParams.getAll("project")).toEqual(["proj_alpha", "proj_beta", "proj_gamma"]);
    expect(read.snapshot().resolved).toBe(true);
    expect(projectsOf()).toEqual(new Set(["proj_alpha", "proj_gamma"]));
    expect(read.snapshot().items.some((item) => isLive(item))).toBe(true);
    expect(read.snapshot().totals?.completed).toBe(5);
    expect(read.snapshot().totals?.running).toBe(3);
    expect(read.snapshot().error).toMatch(/beta/);
    expect(read.snapshot().error).not.toMatch(/alpha|gamma/);
    stream("proj_alpha").emit("work_item", JSON.stringify({ entity_id: "wi_example", entity_revision: 1 }), "1");
    await vi.advanceTimersByTimeAsync(LIVE_DELTA_WINDOW_MS);
    expect(reads).toHaveLength(2);
    expect(reads[1]!.searchParams.getAll("project")).toEqual(["proj_alpha"]);
    expect(reads[1]!.searchParams.getAll("item")).toEqual(["wi_example"]);
    expect(read.snapshot().error).toMatch(/beta/);
    expect(projectsOf()).toEqual(new Set(["proj_alpha", "proj_gamma"]));

    pending = false;
    await vi.advanceTimersByTimeAsync(30_000);
    expect(reads).toHaveLength(2);
    stream("proj_beta").emit("activity", JSON.stringify({ sequence: 1, gap: false, deltas: [] }), "1");
    await vi.advanceTimersByTimeAsync(499);
    expect(reads).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(1);
    expect(reads).toHaveLength(3);
    expect(reads[2]!.searchParams.has("item")).toBe(false);
    expect(read.snapshot().error).toBeNull();
    expect(projectsOf()).toEqual(new Set(["proj_alpha", "proj_beta", "proj_gamma"]));
    expect(read.snapshot().totals?.completed).toBe(10);
    expect(read.snapshot().totals?.running).toBe(7);
  } finally {
    stop();
    clearBoardCache();
    await vi.advanceTimersByTimeAsync(0);
  }
});

it("counts the other projects while one project's counts are pending and retries those counts on its next activity frame with backoff", async () => {
  vi.spyOn(Math, "random").mockReturnValue(0);
  vi.spyOn(disk, "readBoardDisk").mockResolvedValue(null);
  vi.spyOn(disk, "updateBoardDisk").mockResolvedValue();
  const fixture = workPaginationFixture();
  await fixture.control();
  let pending = true;
  const reads: URL[] = [];
  const client = makeWorkHttp({ ...fixture.client.http, fetch: async (input, init) => {
    const response = await fixture.fetch(input, init);
    if (!boardRequest(input)) return response;
    reads.push(new URL(input, "http://fixture.test"));
    const body = await response.json() as BoardBody;
    for (const entry of body.projects) {
      entry.work = boardWork(entry.project.project_id === "proj_beta" ? 5 : 2, 1);
      if (pending && entry.project.project_id === "proj_beta") delete entry.work;
    }
    return Response.json(body);
  } });
  const read = getBoardRead(fixture.client, client, null, DEFAULT_VIEW_STATE);
  const stop = read.subscribe(() => {});
  stops.push(stop);
  try {
    read.start();
    for (const source of Source.instances) source.emit("open");
    await vi.advanceTimersByTimeAsync(0);
    expect(new Set(read.snapshot().items.map((item) => item.projectId))).toEqual(new Set(["proj_alpha", "proj_beta"]));
    expect(read.snapshot().totals?.completed).toBe(2);
    expect(read.snapshot().error).toMatch(/counts.*beta/);
    pending = false;
    await vi.advanceTimersByTimeAsync(30_000);
    expect(reads).toHaveLength(1);
    Source.instances.find((source) => source.url.includes("/projects/proj_beta/"))!.emit("activity", JSON.stringify({ sequence: 1, gap: false, deltas: [] }), "1");
    await vi.advanceTimersByTimeAsync(499);
    expect(reads).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(reads).toHaveLength(2);
    expect(read.snapshot().totals?.completed).toBe(7);
    expect(read.snapshot().error).toBeNull();
  } finally {
    stop();
    clearBoardCache();
    await vi.advanceTimersByTimeAsync(0);
  }
});

it("drops an in-flight item delta that a reset's full board read supersedes", async () => {
  vi.spyOn(disk, "readBoardDisk").mockResolvedValue(null);
  vi.spyOn(disk, "updateBoardDisk").mockResolvedValue();
  const fixture = workPaginationFixture();
  await fixture.control();
  const shipped: Record<string, number> = { proj_alpha: 2, proj_beta: 5 };
  let hold: (() => void) | undefined;
  let holdNext = false;
  const client = makeWorkHttp({ ...fixture.client.http, fetch: async (input, init) => {
    if (!boardRequest(input)) return fixture.fetch(input, init);
    const counted = { ...shipped };
    if (holdNext) {
      holdNext = false;
      await new Promise<void>((resolve) => { hold = resolve; });
    }
    const body = await (await fixture.fetch(input, init)).json() as BoardBody;
    for (const entry of body.projects) entry.work = boardWork(counted[entry.project.project_id]!, 0);
    return Response.json(body);
  } });
  const read = getBoardRead(fixture.client, client, null, DEFAULT_VIEW_STATE);
  const stop = read.subscribe(() => {});
  stops.push(stop);
  const stream = (id: string) => Source.instances.find((source) => source.url.includes(`/projects/${id}/`))!;
  try {
    read.start();
    for (const source of Source.instances) source.emit("open");
    await vi.advanceTimersByTimeAsync(0);
    expect(read.snapshot().totals?.completed).toBe(7);

    shipped.proj_alpha = 4;
    holdNext = true;
    stream("proj_alpha").emit("work_item", JSON.stringify({ entity_id: "wi_alpha", entity_revision: 1 }), "1");
    await vi.advanceTimersByTimeAsync(LIVE_DELTA_WINDOW_MS);
    expect(hold).toBeDefined();
    shipped.proj_alpha = 6;
    stream("proj_beta").emit("reset", "{}", "3");
    await vi.advanceTimersByTimeAsync(0);
    expect(read.snapshot().totals?.completed).toBe(11);
    hold!();
    await vi.advanceTimersByTimeAsync(0);
    expect(read.snapshot().totals?.completed).toBe(11);
  } finally {
    hold?.();
    stop();
    clearBoardCache();
    await vi.advanceTimersByTimeAsync(0);
  }
});

it("closes native reconnect and resumes the shared cursor without refreshing subscribers", async () => {
  const client = http();
  const changed = vi.fn();
  const opened = vi.fn();
  stops.push(subscribeProjectEvents(client, "p", { work_item: changed, open: opened }));
  stops.push(subscribeProjectEvents(client, "p", { "health.findings": vi.fn() }));
  expect(Source.instances).toHaveLength(1);
  const first = Source.instances[0]!;
  first.emit("work_item", '{"entity_id":"i","entity_revision":2}', "19");
  first.emit("checkpoint", "{}", "42");
  first.emit("error");
  expect(first.close).toHaveBeenCalledOnce();
  await vi.advanceTimersByTimeAsync(30_000);
  expect(Source.instances).toHaveLength(2);
  expect(Source.instances[1]!.url).toContain("since=42");
  Source.instances[1]!.emit("work_item", '{"entity_id":"i","entity_revision":2}', "19");
  expect(changed).toHaveBeenCalledOnce();
  expect(opened).not.toHaveBeenCalled();
});

import { observeProjectQuery, subscribeProjectQuery, PROJECT_SNAPSHOT_BUFFER } from "../src/app/work/lib/projectEvents.ts";

it("leaves failures idle without events and cancels superseded refreshes", async () => {
  const refresh = vi.fn();
  const query = subscribeProjectQuery(http(), "p", { topics: ["work_item"], apply: () => query.refresh(), refresh });
  stops.push(query.close);
  query.beginSnapshot().fail();
  await vi.advanceTimersByTimeAsync(18_000);
  expect(refresh).not.toHaveBeenCalled();
  Source.instances[0]!.emit("work_item", "{}", "1");
  await vi.advanceTimersByTimeAsync(499);
  expect(refresh).not.toHaveBeenCalled();
  query.beginSnapshot().complete();
  query.refresh();
  query.beginSnapshot().complete();
  query.refresh();
  await vi.advanceTimersByTimeAsync(0);
  expect(refresh).toHaveBeenCalledOnce();
  await vi.advanceTimersByTimeAsync(30_000);
  expect(refresh).toHaveBeenCalledOnce();
});

it("preserves a reset restart while a failed snapshot refresh is waiting", async () => {
  vi.spyOn(Math, "random").mockReturnValue(0);
  const refresh = vi.fn();
  const restart = vi.fn();
  const query = subscribeProjectQuery(http(), "p", { topics: ["work_item"], apply: () => query.refresh(), refresh, restart });
  stops.push(query.close);
  const snapshot = query.beginSnapshot();
  Source.instances[0]!.emit("work_item", "{}", "1");
  snapshot.fail();
  Source.instances[0]!.emit("reset", "{}", "2");
  query.beginSnapshot().complete(3);
  await vi.advanceTimersByTimeAsync(499);
  expect(restart).not.toHaveBeenCalled();
  await vi.advanceTimersByTimeAsync(1);
  expect(restart).toHaveBeenCalledOnce();
  expect(refresh).not.toHaveBeenCalled();
  expect(Source.instances.at(-1)!.url).toContain("since=3");
});

it("buffers above the snapshot watermark once and accepts sequence skips and entity revisions", async () => {
  const changed = vi.fn();
  const refresh = vi.fn();
  const query = subscribeProjectQuery(http(), "p", { topics: ["work_item"], apply: changed, refresh });
  stops.push(query.close);
  const snapshot = query.beginSnapshot();
  const source = Source.instances[0]!;
  const emit = (id: string, revision: number) => source.emit("work_item", JSON.stringify({ entity_id: "i", entity_revision: revision }), id);
  emit("9", 1);
  emit("37", 2);
  emit("37", 2);
  expect(changed).not.toHaveBeenCalled();
  snapshot.complete(12);
  expect(changed).toHaveBeenCalledOnce();
  emit("81", 2);
  emit("150", 3);
  expect(changed).toHaveBeenCalledTimes(2);
  expect(refresh).not.toHaveBeenCalled();
});

it("restarts an overflowing snapshot and discards its late response", async () => {
  const releases: ((value: { value: string; watermark: number }) => void)[] = [];
  const applied = vi.fn();
  const event = vi.fn();
  const load = vi.fn(() => new Promise<{ value: string; watermark: number }>((resolve) => releases.push(resolve)));
  const query = observeProjectQuery(http(), "p", { topics: ["work_item"], load, apply: applied, event });
  stops.push(() => { query.close(); releases.forEach((release) => release({ value: "cleanup", watermark: 9999 })); });
  const source = Source.instances[0]!;
  for (let i = 1; i <= PROJECT_SNAPSHOT_BUFFER + 1; i++) source.emit("work_item", JSON.stringify({ entity_id: "i", entity_revision: i }), String(i));
  await Promise.resolve();
  expect(load).toHaveBeenCalledTimes(2);
  releases[0]!({ value: "stale", watermark: 0 });
  releases[1]!({ value: "fresh", watermark: PROJECT_SNAPSHOT_BUFFER + 1 });
  await Promise.resolve();
  expect(applied).toHaveBeenCalledExactlyOnceWith("fresh");
  expect(event).not.toHaveBeenCalled();
});

it("coalesces reset per query generation and resumes from the oldest replacement snapshot", async () => {
  const client = http();
  const changes = vi.fn();
  const snapshots: ReturnType<ReturnType<typeof subscribeProjectQuery>["beginSnapshot"]>[] = [];
  const queries = ["work_item", "health.findings"].map((topic) => {
    const query = subscribeProjectQuery(client, "p", { topics: [topic], apply: changes,
      refresh: () => snapshots.push(query.beginSnapshot()) });
    stops.push(query.close);
    return query;
  });
  const source = Source.instances[0]!;
  source.emit("checkpoint", "{}", "10");
  source.emit("reset", "{}", "100");
  source.emit("reset", "{}", "100");
  await Promise.resolve();
  expect(snapshots).toHaveLength(2);
  await vi.advanceTimersByTimeAsync(30_000);
  expect(Source.instances).toHaveLength(1);
  snapshots[0]!.complete(102);
  snapshots[1]!.complete(101);
  expect(Source.instances).toHaveLength(2);
  expect(Source.instances[1]!.url).toContain("since=101");
  expect(changes).not.toHaveBeenCalled();
  queries.forEach((query) => query.close());
});

it("never rewinds a shared cursor for late subscribers or overlapping snapshots", async () => {
  const client = http();
  const options = { topics: ["work_item"], apply: vi.fn(), refresh: vi.fn() };
  const first = subscribeProjectQuery(client, "p", options);
  stops.push(first.close);
  const old = first.beginSnapshot();
  const recent = first.beginSnapshot();
  Source.instances[0]!.emit("checkpoint", "{}", "88");
  recent.complete(70);
  old.complete(1);
  const late = subscribeProjectQuery(client, "p", options);
  stops.push(late.close);
  late.beginSnapshot().complete(2);
  Source.instances[0]!.emit("error");
  await vi.advanceTimersByTimeAsync(30_000);
  expect(Source.instances[1]!.url).toContain("since=88");
});

it("resumes visible tabs by checkpoint without blanket invalidation or stale generation delivery", () => {
  let visibility = "visible";
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility as DocumentVisibilityState);
  const client = http();
  const statusChanges = vi.fn();
  stops.push(subscribeProjectStreamStatus(client, statusChanges));
  const apply = vi.fn();
  const refresh = vi.fn();
  const query = subscribeProjectQuery(client, "p", { topics: ["work_item"], apply, refresh });
  stops.push(query.close);
  const source = Source.instances[0]!;
  source.readyState = 1;
  source.emit("open");
  expect(projectStreamStatus(client)).toBe("live");
  source.emit("checkpoint", "{}", "9007199254740993");
  statusChanges.mockClear();
  visibility = "hidden";
  document.dispatchEvent(new Event("visibilitychange"));
  expect(source.close).toHaveBeenCalledOnce();
  expect(projectStreamStatus(client)).toBe("synchronizing");
  expect(statusChanges).toHaveBeenCalled();
  visibility = "visible";
  document.dispatchEvent(new Event("visibilitychange"));
  const replacement = Source.instances[1]!;
  expect(replacement.url).toContain("since=9007199254740993");
  expect(replacement.readyState).toBe(0);
  expect(projectStreamStatus(client)).toBe("synchronizing");
  const lateOpen = vi.fn();
  stops.push(subscribeProjectEvents(client, "p", { open: lateOpen }));
  expect(lateOpen).not.toHaveBeenCalled();
  replacement.readyState = 1;
  replacement.emit("open");
  expect(projectStreamStatus(client)).toBe("live");
  expect(lateOpen).toHaveBeenCalledOnce();
  source.emit("work_item", "{}", "9007199254740995");
  replacement.emit("work_item", "{}", "9007199254740994");
  expect(apply).toHaveBeenCalledOnce();
  expect(refresh).not.toHaveBeenCalled();
});

it.each([
  { random: 0, firstDelay: 500, cappedDelay: 15_000 },
  { random: 0.5, firstDelay: 750, cappedDelay: 22_500 },
  { random: 0.99, firstDelay: 995, cappedDelay: 29_850 },
])("grows retries, caps every wait at 30 seconds and varies jitter with random=$random", async ({ random, firstDelay, cappedDelay }) => {
  vi.spyOn(Math, "random").mockReturnValue(random);
  const stop = subscribeProjectEvents(http(), "p", {});
  stops.push(stop);
  const delays: number[] = [];
  for (let attempt = 0; attempt < 12; attempt++) {
    const count = Source.instances.length;
    const startedAt = Date.now();
    Source.instances.at(-1)!.emit("error");
    expect(Source.instances).toHaveLength(count);
    await vi.advanceTimersToNextTimerAsync();
    expect(Source.instances).toHaveLength(count + 1);
    const delay = Date.now() - startedAt;
    expect(delay).toBeGreaterThan(0);
    expect(delay).toBeLessThanOrEqual(30_000);
    if (attempt > 0 && attempt < 5) expect(delay).toBeGreaterThan(delays.at(-1)!);
    delays.push(delay);
  }
  expect(delays[0]).toBe(firstDelay);
  expect(delays.slice(-3)).toEqual([cappedDelay, cappedDelay, cappedDelay]);
  Source.instances.at(-1)!.emit("error");
  stop();
  expect(vi.getTimerCount()).toBe(0);
  const count = Source.instances.length;
  await vi.advanceTimersByTimeAsync(30_000);
  expect(Source.instances).toHaveLength(count);
});

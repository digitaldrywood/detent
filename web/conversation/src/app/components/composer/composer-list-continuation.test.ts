import { describe, expect, it } from "vitest";

import { nextOrderedMarkerText } from "./composer-list-continuation.ts";

describe("nextOrderedMarkerText", () => {
  it.each([
    ["1.", "2."],
    ["1)", "2)"],
  ])("counts %s up to %s", (marker, expected) => {
    expect(nextOrderedMarkerText(marker)).toBe(expected);
  });
});

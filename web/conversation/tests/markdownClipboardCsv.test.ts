// @vitest-environment jsdom
import { describe, expect, it } from "vitest";

import { serializeTableElementToCsv } from "../src/markdown-clipboard";

function table(html: string): Element {
  const host = document.createElement("div");
  host.innerHTML = html;
  const element = host.querySelector("table");
  if (element === null) throw new Error("table fixture missing");
  return element;
}

describe("serializeTableElementToCsv", () => {
  it.each([
    ["a lone blank header", "<table><thead><tr><th></th></tr></thead></table>", '""'],
    ["a table with no cells", "<table></table>", ""],
    ["two columns", "<table><tbody><tr><td>a</td><td>b</td></tr></tbody></table>", "a,b"],
  ])("serializes %s", (_name, html, expected) => {
    expect(serializeTableElementToCsv(table(html))).toBe(expected);
  });
});
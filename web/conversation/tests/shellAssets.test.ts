import { readFileSync } from "node:fs";

import { expect, it } from "vitest";

const shell = readFileSync(new URL("../index.html", import.meta.url), "utf8");

it.each([
  'rel="icon" type="image/svg+xml" href="/static/app/conversation/favicon.svg"',
  'rel="icon" type="image/png" sizes="32x32" href="/static/app/conversation/favicon-32.png"',
  'rel="apple-touch-icon" sizes="180x180" href="/static/app/conversation/apple-touch-icon.png"',
])("links the Detent icon %s from the shell", (link) => {
  expect(shell).toContain(link);
});

it.each(["favicon.svg", "favicon-32.png", "apple-touch-icon.png"])("ships %s with the client", (file) => {
  expect(readFileSync(new URL(`../public/${file}`, import.meta.url)).length).toBeGreaterThan(0);
});

// Real shared-entry client preview with fixture providers on an ephemeral port.
const fs = require("node:fs");
const path = require("node:path");
const { spawn } = require("node:child_process");

const CONTROLLER_LINE = /Entry preview controller:\s+(\S+)/;

function spawnEntryProcess(env) {
  const binary = process.env.DETENT_ENTRY_PREVIEW_BINARY;
  return spawn(binary || "go", binary
    ? ["-test.run=^TestSharedOriginClientPreview$", "-test.v", "-test.timeout=25m"]
    : ["test", "-tags=detent_hostedpreview", "-p", "4", "./internal/cloudentry", "-run", "^TestSharedOriginClientPreview$", "-count=1", "-v", "-timeout", "25m"], {
    env: { ...process.env, NO_COLOR: "1", ...env },
    stdio: ["ignore", "pipe", "pipe"],
  });
}

async function startEntryPreviewController() {
  const scratch = process.env.TMPDIR || process.env.TMP || process.env.TEMP;
  if (!scratch) throw new Error("The shared-entry preview requires a scratch directory");
  const evidenceDir = path.join(scratch, "playwright-evidence", "entry-preview-controller");
  fs.mkdirSync(evidenceDir, { recursive: true });
  const logPath = path.join(evidenceDir, "entry-preview-controller.log");
  fs.writeFileSync(logPath, "");

  const child = spawnEntryProcess({ DETENT_ENTRY_PREVIEW_CONTROL: "1" });
  let output = "";
  const exited = new Promise((resolve) => child.once("close", resolve));
  const terminate = async () => {
    if (!child.pid || child.exitCode !== null || child.signalCode !== null) return;
    const timeout = setTimeout(() => child.kill("SIGKILL"), 15_000);
    try {
      child.kill("SIGTERM");
      await exited;
    } finally { clearTimeout(timeout); }
  };
  let controllerPath;
  try {
    controllerPath = await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error(`Entry preview controller timed out:\n${output}`)), 180_000);
      const finish = (error, value) => { clearTimeout(timeout); error ? reject(error) : resolve(value); };
      const collect = (chunk) => {
        const text = chunk.toString();
        output += text;
        fs.appendFileSync(logPath, text);
        const match = output.match(CONTROLLER_LINE);
        if (match) finish(null, match[1]);
      };
      child.stdout.on("data", collect);
      child.stderr.on("data", collect);
      child.once("error", (error) => finish(error));
      child.once("exit", (code) => finish(new Error(`Entry preview controller exited ${code}:\n${output}`)));
    });
  } catch (error) {
    await terminate();
    throw error;
  }
  const controller = JSON.parse(fs.readFileSync(controllerPath, "utf8"));
  let stopped = false;
  return {
    url: controller.url,
    logPath,
    async stop() {
      if (stopped) return;
      stopped = true;
      const timeout = setTimeout(() => child.kill("SIGKILL"), 15_000);
      try {
        await fetch(controller.stop, { method: "POST", signal: AbortSignal.timeout(5_000) }).catch(() => {});
        await exited;
      } finally { clearTimeout(timeout); }
    },
  };
}

async function startEntryPreview(options = {}) {
  const controllerURL = process.env.DETENT_ENTRY_PREVIEW_CONTROLLER;
  if (controllerURL) {
    const response = await fetch(`${controllerURL}/instances`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ fallback: Boolean(options.fallback) }),
      signal: AbortSignal.timeout(180_000),
    });
    if (!response.ok) {
      const detail = await response.text().catch(() => "");
      throw new Error(`Entry preview controller failed (${response.status}): ${detail}`);
    }
    const fixture = await response.json();
    let stopped = false;
    return {
      fixture,
      async stop() {
        if (stopped) return;
        stopped = true;
        await fetch(fixture.stop, { method: "POST", signal: AbortSignal.timeout(5_000) }).catch(() => {});
      },
    };
  }
  const scratch = process.env.TMPDIR || process.env.TMP || process.env.TEMP;
  if (!scratch) throw new Error("The shared-entry preview requires a scratch directory");
  const directory = fs.mkdtempSync(path.join(scratch, "entry-login-"));
  const child = spawnEntryProcess({
    DETENT_SHARED_ORIGIN_CLIENT_PREVIEW: directory,
    DETENT_ENTRY_FALLBACK_PREVIEW: options.fallback ? "1" : "",
  });
  let output = "";
  const exited = new Promise((resolve) => child.once("close", resolve));
  const stop = async (fixture) => {
    if (!child.pid || child.exitCode !== null || child.signalCode !== null) return;
    const timeout = setTimeout(() => child.kill("SIGKILL"), 15_000);
    try {
      if (fixture) await fetch(fixture.stop, { method: "POST", signal: AbortSignal.timeout(5_000) }).catch(() => {});
      else child.kill("SIGTERM");
      await exited;
    } finally { clearTimeout(timeout); }
  };
  try {
    await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error(`Shared-entry preview timed out:\n${output}`)), 180_000);
      const finish = (error) => { clearTimeout(timeout); error ? reject(error) : resolve(); };
      const collect = (chunk) => {
        output += chunk.toString();
        fs.appendFileSync(path.join(directory, "preview.log"), chunk);
        if (output.includes("shared-origin client preview:")) finish();
      };
      child.stdout.on("data", collect);
      child.stderr.on("data", collect);
      child.once("error", finish);
      child.once("exit", (code) => finish(new Error(`Shared-entry preview exited ${code}:\n${output}`)));
    });
    const fixture = JSON.parse(fs.readFileSync(path.join(directory, "shared-origin-client-preview.json"), "utf8"));
    return { fixture, stop: () => stop(fixture) };
  } catch (error) { await stop(); throw error; }
}

module.exports = { startEntryPreview, startEntryPreviewController };

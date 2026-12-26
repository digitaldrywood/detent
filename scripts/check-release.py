import concurrent.futures
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import time


STEPS = (
    "assets", "app", "generated", "migrations", "build",
    "windows-build-amd64", "windows-vet", "windows-build-arm64", "vet", "lint",
    "race", "subprocess-lifecycle", "full",
    "security", "browser",
)
PRIORITY = (
    "assets",
    "race", "browser", "app", "lint",
    "generated", "migrations", "subprocess-lifecycle", "build", "vet",
    "windows-build-amd64", "windows-vet", "windows-build-arm64",
    "security", "full",
)
FULL_PRIORITY_PACKAGES = (
    "github.com/digitaldrywood/detent/internal/hubclient/nativechange",
    "github.com/digitaldrywood/detent/internal/hubserver",
    "github.com/digitaldrywood/detent/internal/hubserver/integration/projects",
    "github.com/digitaldrywood/detent/internal/runner",
    "github.com/digitaldrywood/detent/internal/hubclient/dispatch",
    "github.com/digitaldrywood/detent/internal/cloudentry",
    "github.com/digitaldrywood/detent/internal/hubserver/integration/coordinator",
    "github.com/digitaldrywood/detent/internal/hubserver/integration/runnerfleet",
    "github.com/digitaldrywood/detent/internal/cli",
    "github.com/digitaldrywood/detent/internal/hubserver/integration/diagnostics",
    "github.com/digitaldrywood/detent/internal/hubserver/integration/githubimport",
    "github.com/digitaldrywood/detent/internal/hubclient/publication",
    "github.com/digitaldrywood/detent/internal/hubserver/postgres/executionrecords",
    "github.com/digitaldrywood/detent/internal/workspace",
    "github.com/digitaldrywood/detent/internal/workspace/validationcmd",
    "github.com/digitaldrywood/detent/internal/hubclient/nochange",
    "github.com/digitaldrywood/detent/internal/hubclient/changesource",
    "github.com/digitaldrywood/detent/internal/hubclient/validation",
    "github.com/digitaldrywood/detent/internal/workspace/landing",
    "github.com/digitaldrywood/detent/internal/hubclient/recovery",
    "github.com/digitaldrywood/detent/internal/hubclient/reviewevidence",
    "github.com/digitaldrywood/detent/internal/hubserver/reports",
)
SMOKE_SPECS = (
    "tests/visual/hub-login.spec.js",
    "tests/visual/conversation-actions.spec.js",
)


def dependencies(step, active_steps=STEPS):
    if step == "assets":
        return set()
    if step == "full":
        return {other for other in active_steps if other != "full"}
    return {"assets"}


MULTI_PROCESS_STEPS = frozenset((
    "full", "race", "browser", "app", "lint",
    "build", "vet", "windows-build-amd64", "windows-vet", "windows-build-arm64",
))


def process_budget(step, total):
    if step == "full":
        return max(1, total // 2)
    if step == "race":
        return max(1, (total * 3) // 8)
    if step == "browser":
        return max(4, total // 2) if total >= 6 else max(1, total // 2)
    if step == "app":
        return max(4, total // 2) if total >= 8 else (max(2, total // 3) if total >= 6 else max(1, total // 4))
    if step in ("vet", "windows-vet", "build", "windows-build-amd64", "windows-build-arm64"):
        return max(2, total // 4) if total >= 4 else 1
    if step == "lint":
        return max(4, total // 2) if total >= 6 else (max(2, total // 2) if total >= 4 else 1)
    return 1


def step_budget(step, total, available, sole_pending):
    budget = process_budget(step, total)
    if sole_pending and step in MULTI_PROCESS_STEPS and available > budget:
        return available
    return budget


def core_share(budget, total):
    return max(1, (os.cpu_count() or 1) * budget // total)


def step_procs(step, budget, total):
    if step == "full":
        cores = core_share(budget, total)
        if cores >= 16:
            return 8
        if cores >= 8:
            return 4
        return max(1, min(budget, 2))
    if total >= 8 and step in (
        "generated", "build", "vet", "windows-build-amd64", "windows-vet", "windows-build-arm64",
    ):
        return max(2, budget)
    return budget


def step_parallel(step, budget, total):
    if step == "full":
        cores = core_share(budget, total)
        return 4 if cores >= 8 else max(1, cores // step_procs(step, budget, total))
    if step == "race":
        return max(1, min(2, budget))
    return step_procs(step, budget, total)


def step_environment(step, budget, total):
    cores = max(2, core_share(budget, total))
    go_procs = step_procs(step, budget, total)
    test_parallel = step_parallel(step, budget, total)
    env = dict(
        os.environ,
        TEST_PROCS=str(go_procs),
        TEST_PARALLEL=str(test_parallel),
        GOMAXPROCS=str(cores),
    )
    env["GOFLAGS"] = shlex.join([*shlex.split(env.get("GOFLAGS", "")), f"-p={go_procs}"])
    return env


def run_step(step, budget, total, directory):
    started = time.monotonic()
    result = 1
    with (directory / f"{step}.log").open("w") as log:
        try:
            procs = step_procs(step, budget, total) if step == "full" else budget
            command = ["bash", "scripts/check-release.sh", str(procs), step]
            env = step_environment(step, budget, total)
            result = subprocess.run(command, env=env, stdout=log, stderr=subprocess.STDOUT,
                                    check=False).returncode
        except (OSError, ValueError) as error:
            print(f"Could not run {step}: {error}", file=log)
    return result, time.monotonic() - started


def run_checks(total):
    scratch = Path(os.environ.get("TMPDIR") or os.environ.get("TMP") or os.environ.get("TEMP") or "tmp")
    scratch.mkdir(parents=True, exist_ok=True)
    directory = Path(tempfile.mkdtemp(prefix="check-release.", dir=scratch)).resolve()
    print(f"Release checks: process budget={total}; logs: {directory}", flush=True)
    only_raw = os.environ.get("DETENT_ONLY_STEPS", "").strip()
    only_steps = {s.strip() for s in only_raw.split(",") if s.strip()} if only_raw else None
    steps = [
        step for step in STEPS
        if (only_steps is None or step in only_steps)
        and (step != "security" or os.environ.get("DETENT_RELEASE_REQUIRE_AUDIT") == "true")
        and (step != "full" or os.environ.get("DETENT_SKIP_FULL") != "true")
    ]
    pending = [step for step in PRIORITY if step in steps]
    running = {}
    completed = {}
    satisfied = set()
    available = total
    with concurrent.futures.ThreadPoolExecutor(max_workers=min(total, len(steps))) as executor:
        while pending or running:
            for step in pending[:]:
                budget = step_budget(step, total, available, len(pending) == 1)
                if budget > available or not dependencies(step, steps).issubset(satisfied):
                    continue
                print(f"Starting {step}: budget={budget}; log: {directory / (step + '.log')}", flush=True)
                running[executor.submit(run_step, step, budget, total, directory)] = (step, budget)
                available -= budget
                pending.remove(step)
            done, _ = concurrent.futures.wait(set(running), return_when=concurrent.futures.FIRST_COMPLETED)
            for future in done:
                step, budget = running.pop(future)
                completed[step] = future.result()
                satisfied.add(step)
                available += budget
                print(f"\n--- {step} ---", flush=True)
                with (directory / f"{step}.log").open() as log:
                    shutil.copyfileobj(log, sys.stdout)
                result, elapsed = completed[step]
                print(f"Finished {step}: exit={result} wall={elapsed:.1f}s", flush=True)
    print("\nRelease check summary:")
    for step in steps:
        result, elapsed = completed[step]
        print(f"  {step}: {'PASS' if result == 0 else 'FAIL'} exit={result} wall={elapsed:.1f}s log={directory / (step + '.log')}")
    failed = any(result != 0 for result, _ in completed.values())
    if not failed:
        print("Release checks passed.")
    return int(failed)


def git(*args):
    env = {key: value for key, value in os.environ.items() if not key.upper().startswith("GIT_")}
    env.update(GIT_NO_REPLACE_OBJECTS="1", GIT_CONFIG_NOSYSTEM="1",
               GIT_CONFIG_SYSTEM=os.devnull, GIT_CONFIG_GLOBAL=os.devnull)
    return subprocess.check_output(["git", "--no-replace-objects", "-C", str(Path.cwd()), *args],
                                   env=env, stderr=subprocess.PIPE).decode()


def validated_release_base():
    if git("rev-parse", "--is-shallow-repository").strip() != "false":
        return None
    tags = git("tag", "--merged", "HEAD", "--list", "v*", "--sort=-version:refname").splitlines()
    validated = {}
    overridden = {}
    for tag in tags:
        if not re.fullmatch(r"v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)", tag):
            continue
        ref = f"refs/tags/{tag}"
        if git("cat-file", "-t", ref).strip() != "tag":
            continue
        contents = git("for-each-ref", "--format=%(contents)", ref)
        match = re.search(r"^<!-- detent-release-provenance:(.*) -->$", contents, re.MULTILINE)
        if not match:
            continue
        try:
            provenance = json.loads(match[1])
            commit = git("rev-parse", f"{ref}^{{commit}}").strip()
            if (provenance["schema"] != 1 or provenance["tag"] != tag
                    or provenance["commit"] != commit):
                continue
            if provenance.get("validation_override") is not None:
                overridden[commit] = (tag, provenance["validation_override"]["reason"])
                continue
            checks = provenance["checks"]
            if any(check["name"] == "scheduled-full-ci"
                   and check["status"] == "completed" and check["conclusion"] == "success"
                   and isinstance(check["status_id"], int) and check["status_id"] > 0
                   for check in checks):
                validated.setdefault(commit, tag)
        except (KeyError, TypeError, ValueError):
            continue
    if not validated:
        return None
    for commit in git("rev-list", "--topo-order", "HEAD").splitlines():
        if commit in overridden:
            tag, reason = overridden[commit]
            scratch = Path("tmp")
            scratch.mkdir(exist_ok=True)
            with tempfile.TemporaryDirectory(dir=scratch) as directory:
                reason_file = Path(directory).resolve() / "reason"
                subprocess.run([
                    "go", "run", "./tools/releaseprovenance", "-verify-override",
                    "-git-directory", str(Path.cwd()), "-tag", tag, "-commit", commit,
                    "-output", str(reason_file),
                ], cwd=Path(__file__).resolve().parents[1], check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
                if reason_file.read_text().rstrip("\n") != reason:
                    return None
            print("Browser comparison: release override requires full validation.", file=sys.stderr)
            return None
        if commit in validated:
            print(f"Browser comparison: validated release={validated[commit]} base={commit}", file=sys.stderr)
            return commit
    return None


def browser_specs():
    try:
        base = validated_release_base()
        if base is None:
            print("Browser comparison: no validated reachable release; running full suite.", file=sys.stderr)
            return ["tests/visual"]
        changed = set(git("diff", "--name-only", "--no-renames", "-z", base, "HEAD").split("\0"))
        changed.update(git("diff", "--name-only", "--no-renames", "-z", "HEAD").split("\0"))
        changed.update(git("ls-files", "--others", "--exclude-standard", "-z").split("\0"))
        changed.discard("")
        for path in sorted(changed):
            name = Path(path).name
            if (path.startswith("docs/") or path.endswith(("_test.go", ".md"))
                    or re.fullmatch(r"(?:test_.+|.+_test)\.py", name)
                    or (path.startswith("scripts/") and re.fullmatch(r"(?:test_.+|.+_test)\.(?:sh|bash|bats)", name))):
                continue
            print(f"Browser comparison: browser-relevant or unknown input changed ({path}); running full suite.", file=sys.stderr)
            return ["tests/visual"]
        if not all(Path(path).is_file() for path in SMOKE_SPECS):
            print("Browser comparison: smoke spec missing; running full suite.", file=sys.stderr)
            return ["tests/visual"]
        return sorted(SMOKE_SPECS)
    except (OSError, subprocess.CalledProcessError, UnicodeError) as error:
        print(f"Browser comparison unavailable ({error}); running full suite.", file=sys.stderr)
        return ["tests/visual"]


def full_packages(exclude=(), shard=None):
    try:
        listed = [
            line.strip()
            for line in subprocess.check_output(["go", "list", "./..."], stderr=subprocess.PIPE).decode().splitlines()
            if line.strip()
        ]
    except (OSError, subprocess.CalledProcessError, UnicodeError):
        return ["./..."]
    excluded = set(exclude)
    if os.environ.get("DETENT_FULL_EXCLUDE_HUBSERVER") == "true" and shard is None:
        excluded.add("github.com/digitaldrywood/detent/internal/hubserver")
    if os.environ.get("DETENT_FULL_EXCLUDE_WORKSPACE") == "true" and shard is None:
        excluded.update(
            {
                "github.com/digitaldrywood/detent/internal/cli",
                "github.com/digitaldrywood/detent/internal/workspace",
                "github.com/digitaldrywood/detent/internal/workspace/landing",
                "github.com/digitaldrywood/detent/internal/workspace/validationcmd",
            }
        )
    present = {pkg for pkg in listed if pkg not in excluded}
    if os.environ.get("DETENT_FULL_SKIP_RACE_COVERED") == "true" and shard is None:
        mod = "github.com/digitaldrywood/detent/"
        markers = (
            "testing.Short()",
            "pgtest",
            "hubtest",
            "hubfixture",
            "pgstoretest",
            "NativeChangePostgres",
            "DispatchPostgres",
            "DETENT_TEST_POSTGRES",
            "ScenarioPostgres",
            "newNativeChangeHub",
        )
        filtered = set()
        for pkg in present:
            rel = pkg[len(mod):] if pkg.startswith(mod) else "."
            if not os.path.isdir(rel):
                filtered.add(pkg)
                continue
            needs_full = False
            for fname in os.listdir(rel):
                if not fname.endswith("_test.go"):
                    continue
                try:
                    content = open(os.path.join(rel, fname), "r", encoding="utf-8", errors="ignore").read()
                except OSError:
                    needs_full = True
                    break
                if any(m in content for m in markers):
                    needs_full = True
                    break
            if needs_full:
                filtered.add(pkg)
        present = filtered
    ordered = [pkg for pkg in FULL_PRIORITY_PACKAGES if pkg in present]
    prioritized = set(ordered)
    ordered.extend(pkg for pkg in listed if pkg in present and pkg not in prioritized)
    shard_spec = shard if shard is not None else os.environ.get("DETENT_FULL_SHARD", "").strip()
    if shard_spec:
        match = re.fullmatch(r"([1-9][0-9]*)/([1-9][0-9]*)", shard_spec)
        if not match:
            raise ValueError(f"invalid shard={shard_spec!r}; expected index/total (e.g. 1/2)")
        index, total = int(match.group(1)), int(match.group(2))
        if index > total:
            raise ValueError(f"invalid shard={shard_spec!r}; index exceeds total")
        ordered = [pkg for idx, pkg in enumerate(ordered) if idx % total == index - 1]
    return ordered or ["./..."]


def hubserver_shard_pattern(shard_spec):
    match = re.fullmatch(r"([1-9][0-9]*)/([1-9][0-9]*)", shard_spec.strip())
    if not match:
        raise ValueError(f"invalid DETENT_HUBSERVER_SHARD={shard_spec!r}; expected index/total (e.g. 1/3)")
    index, total = int(match.group(1)), int(match.group(2))
    if index > total:
        raise ValueError(f"invalid DETENT_HUBSERVER_SHARD={shard_spec!r}; index exceeds total")
    output = subprocess.check_output(
        ["go", "test", "-list", "^Test", "./internal/hubserver"],
        stderr=subprocess.PIPE,
    ).decode()
    tests = sorted({line.strip() for line in output.splitlines() if line.strip().startswith("Test")})
    selected = [name for idx, name in enumerate(tests) if idx % total == index - 1]
    if not selected:
        raise ValueError(f"hubserver shard {shard_spec} selected 0 tests")
    return "^(" + "|".join(re.escape(name) for name in selected) + ")$"


if __name__ == "__main__":
    if sys.argv[1:] == ["browser-specs"]:
        print("\n".join(browser_specs()))
    elif sys.argv[1:] == ["full-packages"]:
        print("\n".join(full_packages()))
    elif sys.argv[1:] == ["race-packages"]:
        print("\n".join(full_packages(shard=os.environ.get("DETENT_RACE_SHARD", "").strip())))
    elif len(sys.argv) == 3 and sys.argv[1] == "hubserver-shard":
        print(hubserver_shard_pattern(sys.argv[2]))
    else:
        raise SystemExit(run_checks(int(sys.argv[1])))

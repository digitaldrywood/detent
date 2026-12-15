"""Bootstrap boundary tests; no network, package installs or real enrollment."""

import io
import hashlib
import json
import os
import pathlib
import select
import signal
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from concurrent.futures import ThreadPoolExecutor
from unittest import mock


PYTHON_LOG = r'''import fcntl, json, os, pathlib, sys
sys.argv = sys.argv[1:]
__file__ = sys.argv[0]
root = pathlib.Path(os.environ["FIXTURE_ROOT"])
name, args = pathlib.Path(sys.argv[0]).name, sys.argv[1:]
record = json.dumps([name, args]) + "\n"
with (root / "calls.jsonl").open("a", encoding="utf-8") as log:
    fcntl.flock(log, fcntl.LOCK_EX)
    log.write(record)
'''

PYTHON_STUB = PYTHON_LOG + r'''
if name == "sha256sum" and args[:1] != ["--check"]:
    import hashlib
    print(hashlib.sha256(pathlib.Path(args[0]).read_bytes()).hexdigest() + "  " + args[0])
elif name == "sha256sum":
    import hashlib
    checksum, filename = sys.stdin.read().split()
    sys.exit(0 if hashlib.sha256(pathlib.Path(filename).read_bytes()).hexdigest() == checksum else 1)
elif name == "npm":
    import shutil
    if os.environ.get("FIXTURE_NPM_POPULATES"):
        npm_cache = pathlib.Path(os.path.join(os.environ["HOME"], ".npm"))
        for entry in ("_cacache", "_logs"):
            (npm_cache / entry).mkdir(parents=True, exist_ok=True)
    prefix = pathlib.Path(args[args.index("--prefix") + 1]) / "bin"
    prefix.mkdir(parents=True, exist_ok=True)
    packages = {"@openai/codex@0.160.0": "codex", "@anthropic-ai/claude-code@2.1.289": "claude", "playwright@1.63.0": "playwright"}
    for package, binary in packages.items():
        if package in args:
            shutil.copy(__file__, prefix / binary)
    if "yaml@2.8.3" in args:
        module = prefix.parent / "lib/node_modules/yaml"
        shutil.copytree(os.environ["FIXTURE_YAML_MODULE"], module, dirs_exist_ok=True)
elif name == "dpkg-query":
    installed = root / (args[-1] + ".version")
    if not installed.exists():
        sys.exit(1)
    if args[0] == "-L":
        if args[-1].startswith("postgresql-client-"):
            print(root / args[-1] / "bin/psql")
            print("/usr/share/doc/postgresql-client/copyright\n" * 4096)
        elif args[-1].startswith("postgresql-"):
            major = args[-1].rsplit("-", 1)[1]
            print(root / "usr/lib/postgresql" / major / "bin/initdb")
            print(root / "usr/lib/postgresql" / major / "bin/postgres")
            print("/usr/share/doc/postgresql/copyright\n" * 4096)
    else:
        print("install ok installed " + installed.read_text())
elif name == "apt-cache":
    candidates = json.loads(os.environ.get("PSQL_CANDIDATES", '{"postgresql-client-17": "17.10-0ubuntu0.25.10.1", "postgresql-17": "17.10-0ubuntu0.25.10.1"}'))
    candidates["docker.io"] = os.environ.get("DOCKER_CANDIDATE", "29.1.3-0ubuntu3~25.10.1")
    print("  Candidate: " + candidates.get(args[-1], "(none)"))
    print("        500 http://archive.ubuntu.com/ubuntu resolute/main amd64 Packages\n" * 4096)
elif name == "apt-get":
    import shutil
    for package, binary in (("bubblewrap", "bwrap"), ("socat", "socat")):
        if package in args:
            shutil.copy(__file__, root / "bin" / binary)
    for arg in args:
        if arg.startswith(("postgresql-client-", "postgresql-", "docker.io=")):
            package, version = arg.split("=", 1)
            if package == "docker.io" and version != os.environ.get("DOCKER_CANDIDATE", "29.1.3-0ubuntu3~25.10.1"):
                sys.exit(100)
            if package.startswith("postgresql-client-"):
                candidates = json.loads(os.environ.get("PSQL_CANDIDATES", '{"postgresql-client-17": "17.10-0ubuntu0.25.10.1", "postgresql-17": "17.10-0ubuntu0.25.10.1"}'))
                if candidates.get(package) != version:
                    print(f"E: Version '{version}' for '{package}' was not found", file=sys.stderr)
                    sys.exit(100)
                if os.environ.get("PSQL_INSTALL_FAIL"):
                    print("E: Failed to fetch https://example.invalid/package", file=sys.stderr)
                    sys.exit(100)
                binary = root / package / "bin/psql"
                if not os.environ.get("PSQL_BINARY_MISSING"):
                    binary.parent.mkdir(parents=True, exist_ok=True)
                    binary.write_text('#!/bin/sh\nprintf "psql (PostgreSQL) ' + package.rsplit("-", 1)[1] + '.10\\n"\n')
                    binary.chmod(0o755)
            elif package.startswith("postgresql-"):
                candidates = json.loads(os.environ.get("PSQL_CANDIDATES", '{"postgresql-client-17": "17.10-0ubuntu0.25.10.1", "postgresql-17": "17.10-0ubuntu0.25.10.1"}'))
                if candidates.get(package) != version:
                    print(f"E: Version '{version}' for '{package}' was not found", file=sys.stderr)
                    sys.exit(100)
                major = package.rsplit("-", 1)[1]
                bin_dir = root / "usr/lib/postgresql" / major / "bin"
                bin_dir.mkdir(parents=True, exist_ok=True)
                if not os.environ.get("PG_INITDB_MISSING"):
                    initdb = bin_dir / "initdb"
                    initdb.write_text('#!/bin/sh\nprintf "initdb (PostgreSQL) ' + major + '.10\\n"\n')
                    initdb.chmod(0o755)
                if not os.environ.get("PG_POSTGRES_MISSING"):
                    postgres = bin_dir / "postgres"
                    postgres.write_text('#!/bin/sh\nprintf "postgres (PostgreSQL) ' + major + '.10\\n"\n')
                    postgres.chmod(0o755)
            (root / (package + ".version")).write_text(version)
elif name == "detent":
    import hashlib
    if args[:3] == ["hub", "runner", "register"]:
        tier = "sandbox"
        for index, arg in enumerate(args):
            if arg == "--isolation-tier":
                tier = args[index + 1]
            elif arg.startswith("--isolation-tier="):
                tier = arg.split("=", 1)[1]
        if tier not in ("sandbox", "native-trusted"):
            sys.exit("--isolation-tier must be sandbox or native-trusted")
        with (root / "tokens.txt").open("a") as tokens:
            tokens.write(os.environ.get("DETENT_RUNNER_ENROLLMENT_TOKEN", "") + "\n")
        config = pathlib.Path(args[args.index("--config") + 1])
        config.parent.mkdir(parents=True, exist_ok=True)
        if not config.exists():
            config.write_text("client:\n  hub_url: https://hub.example\nglobal:\n  max_concurrent_agents: 2\n")
            runner_key = hashlib.sha256(str(config).encode()).hexdigest()
            identity = {"schema": 1, "identity": {"runner_id": "runner_" + runner_key, "project_ids": ["prj_example", "prj_second"]}, "credential": "fixture_credential_" + runner_key}
            (config.parent / "identity.json").write_text(json.dumps(identity))
            (root / (identity["identity"]["runner_id"] + ".json")).write_text(json.dumps(identity))
    elif args == ["--format", "pretty", "version"]:
        print("version: 0.117.41\ncommit: " + "a" * 40 + "\nbuild date: unknown")
    else:
        if "--headless" in args:
            config = pathlib.Path(args[args.index("--config") + 1])
            identity = json.loads(config.with_name("identity.json").read_text())
            registered = json.loads((root / (identity["identity"]["runner_id"] + ".json")).read_text())
            if identity != registered:
                sys.exit("runner credential does not match enrollment")
        (root / "detent-cwd").write_text(os.getcwd())
        keys = ("MAKEFLAGS", "TMPDIR", "XDG_CACHE_HOME", "GOMODCACHE", "npm_config_cache", "PLAYWRIGHT_BROWSERS_PATH")
        (root / "detent-env.json").write_text(json.dumps({key: os.environ.get(key) for key in keys}))
        print("v0.117.41")
elif name == "sprite-env":
    if args[:2] == ["services", "get"]:
        sys.exit(0 if (root / ("service-" + args[2] + ".json")).exists() else 1)
    elif args[:2] == ["services", "create"]:
        (root / ("service-" + args[2] + ".json")).write_text(json.dumps(args))
    elif args[:2] == ["checkpoints", "create"]:
        if os.environ.get("CHECKPOINT_FAIL"):
            sys.exit(1)
        print('{"id":"v1"}')

'''

STUB = r'''#!/bin/bash
set -e
name=${0##*/}
status=0
execute=false
case $name in
    curl)
        output=
        previous=
        for arg in "$@"; do
            [[ $previous != --location ]] || url=$arg
            [[ $previous != --output ]] || destination=$arg
            previous=$arg
        done
        if [[ $url == */go.mod ]]; then
            printf 'module fixture\ngo 1.26\ntoolchain go1.26.6\n' > "$destination"
        elif [[ $url == */go1.*.sha256 ]]; then
            cp -- "$FIXTURE_ROOT/go.sha256" "$destination"
        elif [[ $url == *checksums.txt || $url == *.sha256 ]]; then
            case $url in
                */cli/cli/*) prefix=gh_ ;;
                */ripgrep/*) prefix=ripgrep- ;;
                *) prefix=detent_ ;;
            esac
            manifest="$FIXTURE_ROOT/${prefix}checksums.txt"
            [[ ${BAD_CHECKSUM:-} != "$prefix" ]] || manifest="$FIXTURE_ROOT/${prefix}bad-checksums.txt"
            cp -- "$manifest" "$destination"
        else
            archive=${url##*/}
            [[ $url != */go1.* ]] || archive=go.tar.gz
            cp -- "$FIXTURE_ROOT/$archive" "$destination"
            if [[ $url == */sharkdp/fd/* && -n ${FD_CORRUPT:-} ]]; then
                printf 'corrupt archive' > "$destination"
            fi
        fi ;;
    uname) if [[ $1 == -s ]]; then output=Linux; else output=${FIXTURE_ARCH:-x86_64}; fi ;;
    nproc) output=${FIXTURE_NPROC:-8} ;;
    id) if [[ $1 == -u ]]; then output=1000; else output=sprite; fi ;;
    findmnt)
        if [[ $* == *--task* ]]; then
            output="rw,upperdir=${DOCKER_SNAPSHOT_ROOT:-/var/lib/docker/containerd/daemon/io.containerd.snapshotter.v1.overlayfs}/snapshots/1/fs"
        elif [[ $* == *snapshots/1/fs ]]; then output=${DOCKER_SNAPSHOT_FILESYSTEM:-ext4}
        elif [[ $* == *--mountpoint* && $* == */var/lib/docker ]]; then output=${DOCKER_FILESYSTEM:-ext4}
        else output="ext4 ${FIXTURE_LOCAL_DISK:-}"; [[ -n ${FIXTURE_LOCAL_DISK:-} ]] || status=1; fi ;;
    unshare) output=; [[ -n ${DOCKER_SUPPORTED:-} ]] || status=1 ;;
    sudo)
        output=
        if [[ $1 == test && $2 == -w && $3 == /sys/fs/cgroup ]]; then
            [[ -n ${DOCKER_SUPPORTED:-} ]] || status=1
        elif [[ $1 == test && ( ${3:-} == /var/run/docker.sock || ${3:-} == /etc/docker/daemon.json ) ]]; then
            status=1
        elif [[ $1 == find && $2 == /var/lib/docker ]]; then
            if [[ -n ${DOCKER_OPERATOR_LAUNCHER:-} ]]; then
                printf '%s\n' "$DOCKER_OPERATOR_LAUNCHER" > "$HOME/.local/lib/detent-sprite-runner/start-docker"
            fi
            output=${DOCKER_ROOT_ENTRY:-}
        else execute=true; fi ;;
    go)
        output=
        case $1 in
            version) output='go version go1.26.6 linux/amd64' ;;
            env) if [[ $2 == GOCACHE ]]; then output=${GOCACHE:-$HOME/.cache/go-build}; else output=${GOMODCACHE:-$HOME/go/pkg/mod}; fi ;;
            clean) if [[ $2 == -cache ]]; then rm -rf -- "${GOCACHE:-$HOME/.cache/go-build}"; else rm -rf -- "${GOMODCACHE:-$HOME/go/pkg/mod}"; fi ;;
            *) if [[ -n ${GO_INSTALL_FAIL:-} ]]; then status=1; else cp -- "$0" "$GOBIN/detent"; fi ;;
        esac ;;
    npm)
        output=
        if [[ $1 == --version ]]; then output=${FIXTURE_NPM_VERSION:-11.6.2}
        elif [[ $1 == config && $2 == get && $3 == cache ]]; then
            output=${npm_config_cache:-${NPM_CONFIG_CACHE:-${FIXTURE_NPMRC_CACHE:-$HOME/.npm}}}
            [[ $output == /* ]] || output="$PWD/$output"
        elif [[ $1 == cache && $2 == verify ]]; then mkdir -p -- "${npm_config_cache:-$HOME/.npm}/_cacache"
        else ''' + "exec " + shlex.quote(sys.executable) + " -S -c " + shlex.quote(PYTHON_STUB) + r''' "$0" "$@"; fi ;;
    bwrap|socat) output="$name fixture"; [[ ${SANDBOX_TOOL_BROKEN:-} != "$name" ]] || status=1 ;;
    rg|fd)
        if [[ ${0%/*} == "$FIXTURE_ROOT/bin" ]]; then
            output="$name 0.0.0"
            [[ $name != rg ]] || output='ripgrep 0.0.0'
        elif [[ $name == rg ]]; then output='ripgrep 15.2.0'; else output='fd 10.3.0'; fi ;;
    codex|claude|gh)
        if [[ ${!#} == status ]]; then
            output=
            case $name in
                codex) auth=.codex/auth.json ;;
                claude) auth=.claude/.credentials.json ;;
                gh) auth=.config/gh/hosts.yml ;;
            esac
            [[ -f $HOME/$auth ]] || status=1
        else
            case $name in
                codex) output='codex-cli 0.160.0' ;;
                claude) output='2.1.289 (Claude Code)' ;;
                gh) if [[ ${0%/*} == "$FIXTURE_ROOT/bin" ]]; then output='gh version 2.0.0 (fixture)'; else output='gh version 2.101.0 (fixture)'; fi ;;
            esac
        fi ;;
    node)
        output=
        if [[ $1 == --version ]]; then output=${FIXTURE_NODE_VERSION:-v24.11.1}
        elif [[ $1 == -p || ${2:-} == */yaml || ${2:-} == setup-manifest ]]; then execute=true
        elif [[ ! -f $FIXTURE_ROOT/chromium-ready || -n ${BROWSER_FAIL:-} ]]; then status=1
        else printf 'PNG fixture' > "${!#}"; output='Chromium fixture: headless screenshot verified'; fi ;;
    docker)
        output=
        args=("$@")
        if [[ $1 == --host ]]; then args=("${args[@]:2}"); fi
        cid=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789
        case ${args[0]} in
            context) output=${DOCKER_FIXTURE_ENDPOINT:-unix:///var/run/docker.sock} ;;
            info)
                if [[ ( ! -f $FIXTURE_ROOT/service-detent-docker.json && -z ${EXISTING_DOCKER:-} ) || -n ${OFFLINE_DOCKER:-} ]]; then
                    status=1
                else output='/var/lib/docker overlayfs'; fi ;;
            --version) output='Docker version 29.1.3, build fixture' ;;
            create)
                if [[ ${DOCKER_PROBE_FAILURE:-} == create-rejected ]]; then
                    printf 'daemon rejected create\n' >&2; status=1
                else
                    printf '%s\n' "${args[4]:-}" "${args[6]:-}" > "$FIXTURE_ROOT/probe-container"
                    if [[ ${DOCKER_PROBE_FAILURE:-} == create ]]; then
                        printf 'Docker create response lost\n' >&2; status=124
                    else
                        printf '%s\n' "$cid" > "${args[2]}"
                    fi
                fi ;;
            ps)
                if [[ -f $FIXTURE_ROOT/probe-container ]]; then
                    { read -r probe_name; read -r probe_label; } < "$FIXTURE_ROOT/probe-container"
                    if [[ -n $probe_name && -n $probe_label && ${args[4]} == "name=^/$probe_name\$" && ${args[6]} == "label=$probe_label" ]]; then
                        output=$cid
                    fi
                fi ;;
            start)
                if [[ ${DOCKER_PROBE_FAILURE:-} == start ]]; then
                    printf 'failed to mount overlay: invalid argument\n' >&2; status=125
                fi ;;
            exec)
                if [[ ${DOCKER_PROBE_FAILURE:-} == exec ]]; then
                    printf 'OCI runtime exec failed: failed to open /proc/70/ns/ipc: Permission denied\n' >&2; status=126
                elif [[ ${DOCKER_PROBE_FAILURE:-} == init && ${args[4]:-} == *docker-init* ]]; then
                    status=1
                fi ;;
            inspect) if [[ ${args[2]} == '{{.State.Pid}}' ]]; then output=1234; else output=0; fi ;;
            stop) [[ -f $FIXTURE_ROOT/probe-container ]] || status=1 ;;
            rm) [[ ${!#} == "$cid" ]] && rm "$FIXTURE_ROOT/probe-container" || status=1 ;;
            *) status=2 ;;
        esac ;;
    dockerd) output= ;;
    playwright) if [[ $1 == install ]]; then : > "$FIXTURE_ROOT/chromium-ready"; output=; else output='Version 1.63.0'; fi ;;
    *) ''' + "exec " + shlex.quote(sys.executable) + " -S -c " + shlex.quote(PYTHON_STUB) + r''' "$0" "$@" ;;
esac
''' + shlex.quote(sys.executable) + " -S -c " + shlex.quote(PYTHON_LOG) + r''' "$0" "$@"
if [[ $execute == true ]]; then
    if [[ $name == node ]]; then exec "$FIXTURE_NODE" "$@"; else exec "$@"; fi
fi
[[ -z $output ]] || printf '%s\n' "$output"
exit "$status"
'''


TOKEN = "det_enroll_fixture_secret"
ENROLLMENT = f"detent hub runner register --url https://hub.example/organizations/org_example --token {TOKEN} --name 'Build host' --capacity 2 --isolation-tier native-trusted --service\n"


def run_fixture_command(command, *, input, env):
    with subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, env=env, text=True,
                          start_new_session=True) as process:
        try:
            stdout, stderr = process.communicate(input, timeout=20)
        except BaseException:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.communicate()
            raise
        return subprocess.CompletedProcess(command, process.returncode, stdout, stderr)


class BootstrapProcessTests(unittest.TestCase):
    def test_timeout_joins_descendants_before_returning(self):
        communicate = subprocess.Popen.communicate

        def expire(process, *args, **kwargs):
            if kwargs.get("timeout") == 20:
                self.assertTrue(select.select([process.stdout], [], [], 5)[0])
                self.assertEqual(process.stdout.readline(), "ready\n")
                raise subprocess.TimeoutExpired(process.args, 20)
            return communicate(process, *args, timeout=5, **kwargs)

        script = "import os; r,w=os.pipe(); child=os.fork(); print('ready',flush=True) if child==0 else None; os.read(r,1) if child==0 else os.waitpid(child,0)"
        with mock.patch.object(subprocess.Popen, "communicate", expire):
            with self.assertRaises(subprocess.TimeoutExpired) as caught:
                run_fixture_command([sys.executable, "-c", script], input="", env=os.environ)
            self.assertEqual(caught.exception.timeout, 20)


class SpriteBootstrapTests(unittest.TestCase):
    def setUp(self):
        # Worker scratch is mandatory; don't let tempfile select host scratch.
        scratch = os.environ.get("TMPDIR") or os.environ.get("TMP") or os.environ.get("TEMP")
        if not scratch:
            self.fail("set TMPDIR, TMP or TEMP for bootstrap tests")
        self.directory = tempfile.TemporaryDirectory(dir=scratch)
        self.addCleanup(self.directory.cleanup)
        self.root = pathlib.Path(self.directory.name)
        self.home = self.root / "sprite home"
        self.home.mkdir()
        self.fake_bin = self.root / "bin"
        self.fake_bin.mkdir()
        for name in ("uname", "nproc", "findmnt", "curl", "npm", "gh", "rg", "fd", "codex", "claude", "sprite-env", "sha256sum", "id", "sudo", "unshare", "dpkg-query", "apt-cache", "apt-get", "node", "docker", "dockerd", "bwrap", "socat"):
            path = self.fake_bin / name
            path.write_text(STUB)
            path.chmod(0o755)
        if shutil.which("timeout") is None:
            timeout_shim = self.fake_bin / "timeout"
            timeout_shim.write_text(
                "#!/bin/bash\n"
                "while [[ $# -gt 0 ]]; do\n"
                "    case $1 in\n"
                "        --kill-after=*) shift ;;\n"
                "        -k|--kill-after|-s|--signal) shift 2 ;;\n"
                "        --*) shift ;;\n"
                "        *) shift; break ;;\n"
                "    esac\n"
                "done\n"
                'exec "$@"\n'
            )
            timeout_shim.chmod(0o755)
        archives = [("go.tar.gz", "go/bin/go")]
        for arch, target in (("amd64", "x86_64-unknown-linux-musl"), ("arm64", "aarch64-unknown-linux-musl")):
            archives.extend((
                (f"detent_0.117.41_linux_{arch}.tar.gz", "detent"),
                (f"gh_2.101.0_linux_{arch}.tar.gz", f"gh_2.101.0_linux_{arch}/bin/gh"),
                (f"ripgrep-15.2.0-{target}.tar.gz", f"ripgrep-15.2.0-{target}/rg"),
                (f"fd-v10.3.0-{target}.tar.gz", f"fd-v10.3.0-{target}/fd"),
            ))
        for archive, binary in archives:
            with tarfile.open(self.root / archive, "w:gz") as bundle:
                data = STUB.encode()
                info = tarfile.TarInfo(binary)
                info.size, info.mode = len(data), 0o755
                bundle.addfile(info, io.BytesIO(data))
        (self.root / "go.sha256").write_text(hashlib.sha256((self.root / "go.tar.gz").read_bytes()).hexdigest())
        for prefix in ("gh_", "ripgrep-", "detent_"):
            bundles = list(self.root.glob(prefix + "*.tar.gz"))
            for bad in (False, True):
                manifest = "".join(("0" * 64 if bad else hashlib.sha256(bundle.read_bytes()).hexdigest())
                                   + "  " + bundle.name + "\n" for bundle in bundles)
                (self.root / (prefix + ("bad-" if bad else "") + "checksums.txt")).write_text(manifest)
        self.script = self.root / "sprite-runner-bootstrap.sh"
        shutil.copyfile(pathlib.Path(__file__).with_name(self.script.name), self.script)
        script = self.script.read_text()
        for target, checksum in (
            ("x86_64-unknown-linux-musl", "2b6bfaae8c48f12050813c2ffe1884c61ea26e750d803df9c9114550a314cd14"),
            ("aarch64-unknown-linux-musl", "996b9b1366433b211cb3bbedba91c9dbce2431842144d925428ead0adf32020b"),
        ):
            digest = hashlib.sha256((self.root / f"fd-v10.3.0-{target}.tar.gz").read_bytes()).hexdigest()
            script = script.replace(checksum, digest)
        self.script.write_text(script)
        node = shutil.which("node")
        module = subprocess.run([node, "-p", "require.resolve('yaml/package.json')"],
                                text=True, capture_output=True, timeout=10)
        self.assertEqual(module.returncode, 0, "Run npm ci from the repository root to install the fixture dependencies: " + module.stderr)
        self.env = dict(os.environ, HOME=str(self.home), FIXTURE_ROOT=str(self.root),
                        FIXTURE_NODE=node, FIXTURE_YAML_MODULE=str(pathlib.Path(module.stdout.strip()).parent),
                        PATH=str(self.fake_bin) + os.pathsep + os.environ["PATH"],
                        TMPDIR=str(self.root))
        for key in ("GOPATH", "GOCACHE", "GOMODCACHE", "XDG_CACHE_HOME", "npm_config_cache", "NPM_CONFIG_CACHE",
                    "GH_CONFIG_DIR", "CODEX_HOME", "DOCKER_CONFIG", "DOCKER_CONTEXT", "DOCKER_HOST", "CLAUDE_CONFIG_DIR", "XDG_CONFIG_HOME"):
            self.env.pop(key, None)
        # The image's existing local Codex link cannot be npm's install prefix.
        bundled = self.home / ".local/bin"
        bundled.mkdir(parents=True)
        (bundled / "codex").symlink_to(self.fake_bin / "codex")

    def run_bootstrap(self, extra=(), enrollment=None):
        if enrollment is None:
            enrollment = ENROLLMENT
        return run_fixture_command(["bash", str(self.script), *extra], input=enrollment,
                                   env=self.env)

    def calls(self):
        log = self.root / "calls.jsonl"
        if not log.exists():
            return []
        return [json.loads(line) for line in log.read_text().splitlines()]

    def registrations(self):
        return [args for command, args in self.calls() if command == "detent" and args[:3] == ["hub", "runner", "register"]]

    def test_concurrent_stub_calls_preserve_complete_log_records(self):
        payload = ('path\\component/"quoted"\n\t\x01' * 512)
        calls = [(name, ["trace", str(index), payload])
                 for index in range(8) for name in ("id", "sprite-env")]

        def invoke(call):
            name, args = call
            return run_fixture_command([str(self.fake_bin / name), *args], input="", env=self.env)

        with ThreadPoolExecutor(max_workers=4) as pool:
            for result in pool.map(invoke, calls):
                self.assertEqual(result.returncode, 0, result.stderr)
        self.assertCountEqual(self.calls(), [[name, args] for name, args in calls])

    def test_sandbox_prerequisites_checked_before_enrollment(self):
        for tool in ("bwrap", "socat"):
            with self.subTest(tool=tool):
                self.env["SANDBOX_TOOL_BROKEN"] = tool
                result = self.run_bootstrap()
                del self.env["SANDBOX_TOOL_BROKEN"]
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Codex sandbox prerequisite " + tool, result.stderr)
                self.assertEqual(self.registrations(), [])
        result = self.run_bootstrap()
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = self.calls()
        for package in ("bubblewrap", "socat"):
            self.assertTrue(any(name == "apt-get" and package in args for name, args in calls))
        registered = next(i for i, (name, args) in enumerate(calls) if name == "detent" and args[:3] == ["hub", "runner", "register"])
        for tool, flag in (("bwrap", "--version"), ("socat", "-V")):
            self.assertTrue(any(name == tool and args == [flag] for name, args in calls[:registered]))

    def test_rerun_preserves_identity_and_keeps_token_out_of_arguments(self):
        # Catches shell evaluation of the pasted command, the token in an
        # argument list or launcher, host-service installation and duplicate services.
        config = self.home / "custom config" / "global.yaml"
        work = self.home / "custom work"
        enrollment = ENROLLMENT.rstrip("\n") + " \\\n  --name 'Sprite $(touch SHOULD_NOT_EXIST); \"quoted\"'" + \
            f" --config='{config}' --workspace-root \"{work}\"\n"
        first = self.run_bootstrap(enrollment=enrollment)
        self.assertEqual(first.returncode, 0, first.stderr)
        identity = config.with_name("identity.json").read_bytes()
        human_config = "instance_name: human edits\nglobal:\n  io:\n    degraded_max_concurrent_agents: 0\n  cpu:\n    degraded_max_concurrent_agents: 3\n"
        config.write_text(human_config)
        second = self.run_bootstrap(enrollment=enrollment.replace("--isolation-tier native-trusted", "--isolation-tier=native-trusted"))
        self.assertEqual(second.returncode, 0, second.stderr)
        self.assertEqual(config.read_text(), human_config)
        self.assertEqual(config.with_name("identity.json").read_bytes(), identity)
        for project in ("prj_example", "prj_second"):
            self.assertIn(str(work / project), first.stderr)
        self.assertFalse(list(self.root.rglob("SHOULD_NOT_EXIST")))
        registrations = self.registrations()
        self.assertEqual(len(registrations), 2)
        self.assertEqual(registrations[0][registrations[0].index("--isolation-tier") + 1], "native-trusted")
        self.assertIn("--isolation-tier=native-trusted", registrations[1])
        for args in registrations:
            self.assertNotIn("--service", args)
            self.assertEqual(args[len(args) - 1 - args[::-1].index("--name") + 1], 'Sprite $(touch SHOULD_NOT_EXIST); "quoted"')
            self.assertEqual(args[args.index("--config") + 1], str(config))
        self.assertEqual((self.root / "tokens.txt").read_text().split(), [TOKEN, TOKEN])
        for _, args in self.calls():
            self.assertFalse(any(TOKEN in arg for arg in args))
        self.assertNotIn(TOKEN, first.stdout + first.stderr + second.stdout + second.stderr)
        services = [args for command, args in self.calls() if command == "sprite-env" and args[:2] == ["services", "create"]]
        self.assertEqual([args[2] for args in services], ["detent-runner", "detent-runner"])
        restarts = [args for command, args in self.calls() if command == "sprite-env" and args[:1] == ["curl"]]
        self.assertEqual(restarts, [["curl", "-X", "POST", "http://sprite/v1/services/detent-runner/restart?duration=1s"]])
        launcher = self.home / ".local/lib/detent-sprite-runner/start"
        self.assertNotIn(TOKEN, launcher.read_text())
        service = subprocess.run(["bash", str(launcher)], env=self.env, text=True, capture_output=True, timeout=20)
        self.assertEqual(service.returncode, 0, service.stderr)
        self.assertEqual((self.root / "detent-cwd").read_text(), str(work.resolve()))
        launched = json.loads((self.root / "detent-env.json").read_text())
        self.assertEqual(launched["MAKEFLAGS"], "-l2")
        self.assertIsNone(launched["XDG_CACHE_HOME"])
        self.assertIn("Sprite resource profile: 8 CPUs; runner Make load limit -l2", first.stdout)
        self.assertIn(["detent", ["--config", str(config), "--headless"]], self.calls())
        self.assertIn("claude auth login", first.stdout)
        self.assertIn("codex login", first.stdout)
        self.assertFalse(list(self.root.glob("sprite-bootstrap.*")))
        downloads = [args for command, args in self.calls() if command == "curl"]
        self.assertTrue(any("/v0.117.41/" in " ".join(args) for args in downloads))
        self.assertFalse(any(command == "go" and args[:1] == ["install"] for command, args in self.calls()))
        for flag in ("--isolation-tier sandbox", "--isolation-tier=sandbox"):
            with self.subTest(flag=flag):
                result = self.run_bootstrap(enrollment=enrollment.replace("--isolation-tier native-trusted", flag))
                self.assertEqual(result.returncode, 0, result.stderr)
                args = self.registrations()[-1]
                if "=" in flag:
                    self.assertIn(flag, args)
                else:
                    self.assertEqual(args[args.index("--isolation-tier") + 1], "sandbox")
                self.assertNotIn(TOKEN, result.stdout + result.stderr + str(self.calls()))

    def test_release_install_records_install_lock(self):
        # Catches a release install the updater reports as an unknown source.
        lock = self.home / ".detent/install.lock"
        binary = self.home / ".local/bin/detent"
        first = self.run_bootstrap()
        self.assertEqual(first.returncode, 0, first.stderr)
        fields = dict(line.split("=", 1) for line in lock.read_text().splitlines())
        self.assertEqual(set(fields), {"binary", "version", "commit", "installed_at", "sha256"})
        self.assertEqual(fields["binary"], str(binary))
        self.assertEqual(fields["version"], "0.117.41")
        self.assertEqual(fields["commit"], "a" * 40)
        self.assertEqual(fields["sha256"], hashlib.sha256(binary.read_bytes()).hexdigest())
        self.assertRegex(fields["installed_at"], r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$")
        lock.unlink()
        (self.root / "calls.jsonl").unlink()
        repair = self.run_bootstrap(enrollment="")
        self.assertEqual(repair.returncode, 0, repair.stderr)
        self.assertTrue(any("/v0.117.41/" in " ".join(args) for command, args in self.calls() if command == "curl"))
        self.assertIn("binary=" + str(binary), lock.read_text().splitlines())
        source = self.root / "source checkout"
        source.mkdir()
        (source / "go.mod").write_text("module fixture\ngo 1.26.6\n")
        self.env["GO_INSTALL_FAIL"] = "1"
        failed = self.run_bootstrap(extra=("--from-source", str(source)), enrollment="")
        del self.env["GO_INSTALL_FAIL"]
        self.assertNotEqual(failed.returncode, 0)
        self.assertIn("binary=" + str(binary), lock.read_text().splitlines())
        built = self.run_bootstrap(extra=("--from-source", str(source)), enrollment="")
        self.assertEqual(built.returncode, 0, built.stderr)
        self.assertFalse(lock.exists())

    def test_pressure_floor_config_merge(self):
        cases = (
            ("fresh", None, {"client": {"hub_url": "https://hub.example"}, "global": {"max_concurrent_agents": 2}}, 1, 1),
            ("retained workspace", f"workspace_root: {self.home / 'retained root'}\n", {"workspace_root": str(self.home / "retained root")}, 1, 1),
            ("no global", "client: {hub_url: https://hub.example}\n", {"client": {"hub_url": "https://hub.example"}}, 1, 1),
            ("missing keys", "# operator config\nclient: {capacity: 4}\nglobal:\n  max_concurrent_agents: 4\n  io:\n    pressure_full_avg10_threshold: 8\n  cpu:\n    pressure_some_avg10_threshold: 60\n",
             {"client": {"capacity": 4}, "global": {"max_concurrent_agents": 4, "io": {"pressure_full_avg10_threshold": 8}, "cpu": {"pressure_some_avg10_threshold": 60}}}, 1, 1),
            ("partial floor", "global: {io: {degraded_max_concurrent_agents: 0}}\n", {"global": {}}, 0, 1),
            ("operator floors", "# keep these floors\nglobal:\n  io: {degraded_max_concurrent_agents: 0}\n  cpu: {degraded_max_concurrent_agents: 3}\nprojects: []\n", {"global": {}, "projects": []}, 0, 3),
            ("null sections", "global:\n  io:\n  cpu:\n", {"global": {}}, 1, 1),
        )
        for name, original, preserved, io_floor, cpu_floor in cases:
            with self.subTest(name=name):
                config = self.home / name / "global.yaml"
                config.parent.mkdir()
                identity = config.with_name("identity.json")
                if original is not None:
                    config.write_text(original)
                    config.chmod(0o640)
                    identity.write_text(json.dumps({"schema": 1, "identity": {"runner_id": "runner_operator", "project_ids": []}, "credential": "operator_fixture_credential"}))
                result = self.run_bootstrap(extra=("--config", str(config)), enrollment="" if original is not None else None)
                self.assertEqual(result.returncode, 0, result.stderr)
                service = json.loads((self.root / "service-detent-runner.json").read_text())
                self.assertEqual(service[service.index("--dir") + 1], str(self.home))
                launch = preserved.get("workspace_root", str(self.home / "detent-runner"))
                self.assertIn(["cd", "--", launch], [shlex.split(line) for line in (self.home / ".local/lib/detent-sprite-runner/start").read_text().splitlines()])
                self.assertNotIn("operator_fixture_credential", result.stdout + result.stderr)
                parsed = subprocess.run([self.env["FIXTURE_NODE"], "-e",
                                         "const fs = require('node:fs'); const YAML = require(process.argv[1]); console.log(JSON.stringify(YAML.parse(fs.readFileSync(process.argv[2], 'utf8'))));",
                                         self.env["FIXTURE_YAML_MODULE"], str(config)],
                                        text=True, capture_output=True, timeout=10)
                self.assertEqual(parsed.returncode, 0, parsed.stderr)
                expected = json.loads(json.dumps(preserved))
                pressure = expected.setdefault("global", {})
                pressure.setdefault("io", {})["degraded_max_concurrent_agents"] = io_floor
                pressure.setdefault("cpu", {})["degraded_max_concurrent_agents"] = cpu_floor
                self.assertEqual(json.loads(parsed.stdout), expected)
                self.assertIn(f"Sprite pressure capacity: io={io_floor}, cpu={cpu_floor}", result.stdout)
                if original is not None:
                    self.assertEqual(json.loads(identity.read_text())["identity"], {"runner_id": "runner_operator", "project_ids": []})
                    self.assertEqual(config.stat().st_mode & 0o777, 0o640)
                    for line in original.splitlines():
                        if line.startswith("#"):
                            self.assertIn(line, config.read_text())
                if name == "operator floors":
                    self.assertEqual(config.read_text(), original)
                merged = config.read_bytes()
                rerun = self.run_bootstrap(extra=("--config", str(config)), enrollment="")
                self.assertEqual(rerun.returncode, 0, rerun.stderr)
                self.assertEqual(config.read_bytes(), merged)

    def test_configured_workspace_root_uses_runner_path_expansion(self):
        default = self.home / "detent-runner"
        cases = (
            ("home relative", "~/retained root", self.home / "retained root", self.home / "retained root"),
            ("home", "~", self.home, self.home),
            ("working directory relative", "relative root", default / "relative root", default),
        )
        for name, configured, root, launch_dir in cases:
            with self.subTest(name=name):
                config = self.home / name / "global.yaml"
                config.parent.mkdir()
                config.write_text(json.dumps({"workspace_root": configured}) + "\n")
                config.with_name("identity.json").write_text(json.dumps({"schema": 1, "identity": {"runner_id": "runner_operator", "project_ids": ["prj_example"]}, "credential": "operator_fixture_credential"}))
                result = self.run_bootstrap(extra=("--config", str(config)), enrollment="")
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f"Managed checkout root: {root}\n", result.stdout)
                self.assertIn(f"New managed checkout for prj_example: {root / 'prj_example'}", result.stderr)
                service = json.loads((self.root / "service-detent-runner.json").read_text())
                self.assertEqual(service[service.index("--dir") + 1], str(self.home))
                launcher = (self.home / ".local/lib/detent-sprite-runner/start").read_text()
                self.assertIn(["cd", "--", str(launch_dir)], [shlex.split(line) for line in launcher.splitlines()])
                self.assertTrue((root / ".tmp").is_dir())
                self.assertNotIn("operator_fixture_credential", result.stdout + result.stderr)

    def test_local_disk_hosts_checkouts_and_caches(self):
        # Catches checkouts or caches left on the persistent network disk, and
        # migrations that override an operator-chosen workspace root.
        disk = self.root / "local disk"
        disk.mkdir()
        self.env["FIXTURE_LOCAL_DISK"] = str(disk)
        self.env["FIXTURE_NPM_POPULATES"] = "1"
        (self.home / ".npm/_logs").mkdir(parents=True)
        local = disk / "detent-runner"
        first = self.run_bootstrap()
        self.assertEqual(first.returncode, 0, first.stderr)
        args = self.registrations()[0]
        self.assertEqual(args[args.index("--workspace-root") + 1], str(local / "work"))
        launcher = self.home / ".local/lib/detent-sprite-runner/start"
        service = subprocess.run(["bash", str(launcher)], env=self.env, text=True, capture_output=True, timeout=20)
        self.assertEqual(service.returncode, 0, service.stderr)
        self.assertEqual((self.root / "detent-cwd").read_text(), str((local / "work").resolve()))
        self.assertEqual(json.loads((self.root / "detent-env.json").read_text()), {
            "MAKEFLAGS": "-l2",
            "TMPDIR": str(local / "work/.tmp"),
            "XDG_CACHE_HOME": None,
            "GOMODCACHE": None,
            "npm_config_cache": None,
            "PLAYWRIGHT_BROWSERS_PATH": None,
        })
        native = {
            self.home / ".cache/go-build": local / "cache/go-build",
            self.home / ".cache/detent": local / "cache/detent",
            self.home / ".cache/golangci-lint": local / "cache/golangci-lint",
            self.home / "go/pkg/mod": local / "cache/go-mod",
            self.home / ".npm": local / "cache/npm",
        }
        for link, target in native.items():
            self.assertTrue(link.is_symlink(), link)
            self.assertEqual(pathlib.Path(os.readlink(link)), target)
        self.assertTrue((local / "cache/npm/_cacache").is_dir())
        self.assertFalse((self.home / ".cache/ms-playwright").is_symlink())
        self.assertIn(f"Local disk: checkouts in {local / 'work'}; native caches linked into {local / 'cache'}", first.stdout)
        shutil.rmtree(local)
        (self.root / "detent-cwd").unlink()
        lost = subprocess.run(["bash", str(launcher)], env=self.env, text=True, capture_output=True, timeout=20)
        self.assertEqual(lost.returncode, 0, lost.stderr)
        self.assertEqual((self.root / "detent-cwd").read_text(), str((local / "work").resolve()))
        for link in native:
            self.assertTrue(link.resolve().is_dir(), link)
        shutil.rmtree(local)
        recovered = self.run_bootstrap(enrollment="")
        self.assertEqual(recovered.returncode, 0, recovered.stderr)
        for link in native:
            self.assertTrue(link.resolve().is_dir(), link)
        for link in (self.home / "go/pkg/mod", self.home / ".npm"):
            link.unlink()
        (self.home / ".npm").mkdir()
        (self.home / ".npm/_cacache").mkdir()
        self.env.update(GOMODCACHE=str(self.root / "operator-modules"))
        operator = self.run_bootstrap(enrollment="")
        del self.env["GOMODCACHE"]
        self.assertEqual(operator.returncode, 0, operator.stderr)
        self.assertFalse((self.home / "go/pkg/mod").exists())
        self.assertFalse((self.home / ".npm").is_symlink())
        self.assertIn(f"Native cache {self.home / '.npm'} already has content", operator.stderr)
        shutil.rmtree(self.home / ".npm")
        (self.home / ".npmrc").write_text("cache = /operator/npm\n")
        npmrc = self.run_bootstrap(enrollment="")
        self.assertEqual(npmrc.returncode, 0, npmrc.stderr)
        self.assertFalse((self.home / ".npm").is_symlink())
        (self.home / ".npmrc").unlink()
        self.assertNotIn("GOMODCACHE", launcher.read_text())
        (self.home / ".config/detent-runner/global.yaml").write_text("workspace_root: custom-relative\n")
        relative = self.run_bootstrap(enrollment="")
        self.assertEqual(relative.returncode, 0, relative.stderr)
        self.assertIn(f"Managed checkout root: {self.home / 'detent-runner' / 'custom-relative'}\n", relative.stdout)
        config = self.home / ".config/detent-runner/global.yaml"
        for name, root, want in (
            ("legacy default", self.home / "detent-runner", local / "work"),
            ("operator root", self.home / "chosen", self.home / "chosen"),
        ):
            with self.subTest(name=name):
                config.write_text(f"# operator config\nworkspace_root: {root}\n")
                rerun = self.run_bootstrap(enrollment="")
                self.assertEqual(rerun.returncode, 0, rerun.stderr)
                parsed = subprocess.run([self.env["FIXTURE_NODE"], "-e",
                                         "const fs = require('node:fs'); const YAML = require(process.argv[1]); console.log(YAML.parse(fs.readFileSync(process.argv[2], 'utf8')).workspace_root);",
                                         self.env["FIXTURE_YAML_MODULE"], str(config)],
                                        text=True, capture_output=True, timeout=10)
                self.assertEqual(parsed.stdout.strip(), str(want), parsed.stderr)
                self.assertIn("# operator config", config.read_text())
                self.assertIn("cd -- " + str(want).replace(" ", "\\ "), launcher.read_text())

    def test_empty_input_reuses_an_existing_registration_only(self):
        # Catches reruns that need a fresh token, and a fresh Sprite that
        # silently starts an unregistered service.
        fresh = self.run_bootstrap(enrollment="")
        self.assertNotEqual(fresh.returncode, 0)
        self.assertIn("not registered yet", fresh.stderr)
        self.assertEqual(self.calls(), [])
        first = self.run_bootstrap()
        self.assertEqual(first.returncode, 0, first.stderr)
        for version in ("gh version 2.101.0", "ripgrep 15.2.0", "fd 10.3.0", "psql (PostgreSQL) 17.10", "Version 1.63.0"):
            self.assertIn(version, first.stdout)
        self.assertIn(["playwright", ["install", "--with-deps", "chromium"]], self.calls())
        npm_installs = [args for command, args in self.calls() if command == "npm" and args[:1] == ["install"]]
        self.assertEqual(len(npm_installs), 1)
        self.assertTrue(set(("@openai/codex@0.160.0", "@anthropic-ai/claude-code@2.1.289", "playwright@1.63.0")).issubset(npm_installs[0]))
        before = len(self.calls())
        rerun = self.run_bootstrap(enrollment="")
        self.assertEqual(rerun.returncode, 0, rerun.stderr)
        self.assertEqual(len(self.registrations()), 1)
        restarts = [args for command, args in self.calls() if command == "sprite-env" and args[:1] == ["curl"]]
        self.assertEqual(len(restarts), 1)
        rerun_calls = self.calls()[before:]
        self.assertFalse(any(command == "curl" or command in ("npm", "apt-get") and args[:1] == ["install"] for command, args in rerun_calls))
        self.assertFalse(any(command == "playwright" and args[:1] == ["install"] for command, args in rerun_calls))
        self.assertIn("headless screenshot verified", rerun.stdout)
        self.assertIn("Docker: skipped:", rerun.stdout)

    def test_rejects_shell_syntax_and_foreign_commands(self):
        # Catches pasted input that would need a shell to mean what it says.
        for enrollment in (
            ENROLLMENT.rstrip("\n") + " --name $(id)\n",
            ENROLLMENT.rstrip("\n") + "; rm -rf /\n",
            ENROLLMENT.rstrip("\n") + " --name \"`id`\"\n",
            ENROLLMENT.rstrip("\n") + " --name 'open\n",
            ENROLLMENT.replace("--token ", ""),
            ENROLLMENT.rstrip("\n") + " --isolation-tier\n",
            ENROLLMENT.rstrip("\n") + " --unknown=value\n",
            ENROLLMENT.rstrip("\n") + " --unknown value\n",
            "detent start --yes\n",
            "detent hub runner register --url https://hub.example/organizations/org_example --service\n",
        ):
            with self.subTest(enrollment=enrollment):
                result = self.run_bootstrap(enrollment=enrollment)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(self.calls(), [])
                self.assertNotIn(TOKEN, result.stderr)
        for flag in ("--isolation-tier 'root'", "--isolation-tier='$(touch SHOULD_NOT_EXIST)'", "--isolation-tier="):
            with self.subTest(flag=flag):
                result = self.run_bootstrap(enrollment=ENROLLMENT.replace("--isolation-tier native-trusted", flag))
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("--isolation-tier must be sandbox or native-trusted", result.stderr)
                args = self.registrations()[-1]
                if "=" in flag:
                    self.assertIn(flag.replace("'", ""), args)
                else:
                    self.assertEqual(args[args.index("--isolation-tier") + 1], "root")
                self.assertFalse(list(self.root.rglob("SHOULD_NOT_EXIST")))
                self.assertNotIn(TOKEN, result.stdout + result.stderr + str(self.calls()))

    def test_source_install_requires_explicit_opt_in(self):
        # Catches building from a checkout during a release bootstrap, and
        # ignoring the source checkout's toolchain when explicitly requested.
        source = self.root / "source checkout"
        source.mkdir()
        (source / "go.mod").write_text("module fixture\ngo 1.26.6\n")
        result = self.run_bootstrap(extra=("--from-source", str(source)))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(["go", ["install", "./cmd/detent"]], self.calls())
        downloads = [args for command, args in self.calls() if command == "curl"]
        self.assertFalse(any("digitaldrywood/detent/releases/download" in " ".join(args) for args in downloads))

    def test_failures_do_not_claim_a_clean_checkpoint(self):
        # A corrupt release must never enroll; a failed checkpoint must return
        # failure while leaving already-enrolled state available for retry.
        for mode, value, expected_registration in (("BAD_CHECKSUM", "gh_", False), ("BAD_CHECKSUM", "ripgrep-", False), ("FD_CORRUPT", "1", False), ("BAD_CHECKSUM", "detent_", False), ("CHECKPOINT_FAIL", "1", True), ("BROWSER_FAIL", "1", False)):
            with self.subTest(mode=mode):
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                self.env[mode] = value
                result = self.run_bootstrap()
                del self.env[mode]
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(bool(self.registrations()), expected_registration)
                self.assertNotIn("Restore this same Sprite:", result.stdout)
                self.assertIn("Last completed step:", result.stderr)
                self.assertIn("Resume inside this same Sprite:", result.stderr)
                self.assertNotIn(TOKEN, result.stdout + result.stderr)
                if mode == "CHECKPOINT_FAIL":
                    original_home = self.env["HOME"]
                    identities = []
                    try:
                        for home in (self.home, self.root / "second sprite home"):
                            with self.subTest(home=home.name):
                                self.env["HOME"] = str(home)
                                auth_files = {}
                                for relative in (".codex/auth.json", ".claude/.credentials.json", ".config/gh/hosts.yml"):
                                    path = home / relative
                                    path.parent.mkdir(parents=True, exist_ok=True)
                                    auth_files[path] = (home.name + ": " + relative).encode()
                                    path.write_bytes(auth_files[path])
                                    path.chmod(0o600)
                                self.env[mode] = value
                                failed = self.run_bootstrap(enrollment="" if home == self.home else ENROLLMENT)
                                del self.env[mode]
                                self.assertNotEqual(failed.returncode, 0)
                                self.assertIn("runner Service configured; verify running state", failed.stderr)
                                config = home / ".config/detent-runner/global.yaml"
                                identity = config.with_name("identity.json").read_bytes()
                                original = config.read_bytes()
                                identities.append(json.loads(identity))
                                (self.root / "calls.jsonl").unlink()
                                resumed = self.run_bootstrap(enrollment="")
                                self.assertEqual(resumed.returncode, 0, resumed.stderr)
                                self.assertFalse(self.registrations())
                                self.assertEqual(config.read_bytes(), original)
                                self.assertEqual(config.with_name("identity.json").read_bytes(), identity)
                                for path, contents in auth_files.items():
                                    self.assertEqual(path.read_bytes(), contents)
                                    self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                                for command in ("codex login", "claude auth login", "gh auth login"):
                                    self.assertNotIn(command, resumed.stdout)
                                self.assertIn("Last completed step: installation checkpoint created", resumed.stdout)
                                launcher = home / ".local/lib/detent-sprite-runner/start"
                                service = subprocess.run(["bash", str(launcher)], env=self.env, text=True, capture_output=True, timeout=20)
                                self.assertEqual(service.returncode, 0, service.stderr)
                        self.assertNotEqual(identities[0]["identity"]["runner_id"], identities[1]["identity"]["runner_id"])
                        self.assertNotEqual(identities[0]["credential"], identities[1]["credential"])
                        for home in (self.home, self.root / "second sprite home"):
                            self.env["HOME"] = str(home)
                            service = subprocess.run(["bash", str(home / ".local/lib/detent-sprite-runner/start")], env=self.env, text=True, capture_output=True, timeout=20)
                            self.assertEqual(service.returncode, 0, service.stderr)
                    finally:
                        self.env["HOME"] = original_home
                        self.env.pop(mode, None)

    def test_updates_outdated_tools_and_repairs_browser(self):
        self.env["FIXTURE_ARCH"] = "aarch64"
        first = self.run_bootstrap()
        self.assertEqual(first.returncode, 0, first.stderr)
        for name in ("gh", "rg", "fd"):
            (self.home / ".local/bin" / name).write_text("#!/bin/sh\nprintf 'old version\\n'\n")
        for name in ("codex", "claude", "playwright"):
            (self.home / ".local/share/detent-runner/npm/bin" / name).write_text("#!/bin/sh\nprintf 'old version\\n'\n")
        (self.root / "postgresql-client-17.version").write_text("old")
        (self.root / "chromium-ready").unlink()
        (self.root / "calls.jsonl").unlink()
        update = self.run_bootstrap(enrollment="")
        self.assertEqual(update.returncode, 0, update.stderr)
        self.assertTrue(any("linux_arm64.tar.gz" in " ".join(args) for command, args in self.calls() if command == "curl"))
        self.assertTrue(any("aarch64-unknown-linux-musl" in " ".join(args) for command, args in self.calls() if command == "curl"))
        self.assertIn(["apt-get", ["install", "-y", "--no-install-recommends", "--allow-downgrades", "--reinstall", "postgresql-client-17=17.10-0ubuntu0.25.10.1"]], self.calls())
        self.assertIn(["playwright", ["install", "--with-deps", "chromium"]], self.calls())
        self.assertIn("headless screenshot verified", update.stdout)

    def test_docker_install_requires_sprite_capabilities(self):
        self.env.update(DOCKER_CANDIDATE="(none)", DOCKER_SUPPORTED="1")
        unavailable = self.run_bootstrap()
        self.assertNotEqual(unavailable.returncode, 0)
        self.assertIn("configured APT repositories provide no Docker package", unavailable.stderr)
        self.assertFalse(any(command in ("curl", "npm", "playwright") for command, _ in self.calls()), unavailable.stdout)
        self.assertFalse(self.registrations())
        self.assertIn("Last completed step: enrollment input and Sprite prerequisites checked", unavailable.stderr)
        self.assertIn("Resume inside this same Sprite:", unavailable.stderr)
        self.assertNotIn(TOKEN, unavailable.stdout + unavailable.stderr)
        self.env.pop("DOCKER_SUPPORTED")
        (self.root / "calls.jsonl").unlink()
        skipped = self.run_bootstrap()
        self.assertEqual(skipped.returncode, 0, skipped.stderr)
        self.assertIn("Docker: skipped:", skipped.stdout)
        self.assertFalse((self.root / "docker.io.version").exists())
        self.assertFalse(any(command == "apt-cache" and args[-1] == "docker.io" for command, args in self.calls()))

        self.env["DOCKER_SUPPORTED"] = "1"
        for candidate in ("29.1.3-0ubuntu3~25.10.1", "29.1.3-0ubuntu4.1"):
            with self.subTest(candidate=candidate):
                self.fresh_sprite()
                self.env["DOCKER_CANDIDATE"] = candidate
                available = self.run_bootstrap()
                self.assertEqual(available.returncode, 0, available.stderr)
                self.assertEqual((self.root / "docker.io.version").read_text(), candidate)
                self.assertIn("PostgreSQL exec and graceful stop verified", available.stdout)
                service = json.loads((self.root / "service-detent-docker.json").read_text())
                launcher = pathlib.Path(service[service.index("--cmd") + 1])
                launched = run_fixture_command(["bash", str(launcher)], input="", env=self.env)
                self.assertEqual(launched.returncode, 0, launched.stderr)
                self.assertIn(["dockerd", ["--data-root", "/var/lib/docker", "--group", "sprite", "--init"]], self.calls())
                self.assertIn(["apt-get", ["install", "-y", "--no-install-recommends", "--allow-downgrades", "docker.io=" + candidate]], self.calls())
                self.assertEqual(self.setup_manifest()["toolchain"]["docker"], candidate)
                identity = self.home / ".config/detent-runner/identity.json"
                enrolled = identity.read_bytes()
                before = len(self.calls())
                rerun = self.run_bootstrap(enrollment="")
                self.assertEqual(rerun.returncode, 0, rerun.stderr)
                self.assertEqual(identity.read_bytes(), enrolled)
                self.assert_preserved_docker(before)
                self.assertFalse((self.root / "probe-container").exists())

    def assert_preserved_docker(self, before):
        for command, args in self.calls()[before:]:
            if command == "apt-get" and args[:1] == ["install"]:
                self.assertFalse(any(arg.startswith("docker.io=") for arg in args))
            if command == "sprite-env":
                self.assertFalse(any("detent-docker" in arg for arg in args) and args[:2] != ["services", "get"])

    def test_docker_probe_preserves_existing_service_and_reports_runtime_failures(self):
        self.env.update(DOCKER_SUPPORTED="1", DOCKER_CANDIDATE="29.1.3-0ubuntu4.1")
        initial = self.run_bootstrap()
        self.assertEqual(initial.returncode, 0, initial.stderr)
        service = self.root / "service-detent-docker.json"
        service.write_text('["operator configuration"]')
        launcher = self.home / ".local/lib/detent-sprite-runner/start-docker"
        launcher.write_text("#!/bin/bash\nexec dockerd --data-root /operator/docker\n")
        identity = self.home / ".config/detent-runner/identity.json"
        paths = (service, launcher, identity, self.root / "docker.io.version",
                 self.root / "unrelated-container", self.root / "unrelated-volume")
        for path in paths[-2:]:
            path.write_text("existing state")
        original = {path: path.read_bytes() for path in paths}
        self.env["DOCKER_CANDIDATE"] = "30.0.0-1"

        for stage, diagnostic, expected in (
            ("create", "Docker create response lost", ["create", "ps", "rm"]),
            ("create-rejected", "daemon rejected create", ["create", "ps"]),
            ("start", "failed to mount overlay: invalid argument", ["create", "start", "rm"]),
            ("exec", "failed to open /proc/70/ns/ipc: Permission denied", ["create", "start", "exec", "rm"]),
            ("", "", ["create", "start", "exec", "stop", "inspect", "rm"]),
        ):
            with self.subTest(stage=stage):
                self.env["DOCKER_PROBE_FAILURE"] = stage
                before = len(self.calls())
                result = self.run_bootstrap(enrollment="")
                if stage:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(diagnostic, result.stderr)
                    self.assertNotIn("PostgreSQL readiness timed out", result.stderr)
                    self.assertFalse(any(cmd == "sprite-env" and args[:2] in (["checkpoints", "create"], ["services", "create"])
                                         for cmd, args in self.calls()[before:]))
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(self.setup_manifest()["toolchain"]["docker"], "29.1.3-0ubuntu4.1")
                self.assert_preserved_docker(before)
                docker_calls = [args[2:] for cmd, args in self.calls()[before:] if cmd == "docker" and args[0] == "--host"]
                self.assertEqual(docker_calls[0], ["info"])
                probe = [args for args in docker_calls if args[0] not in ("info", "--version")]
                self.assertFalse((self.root / "probe-container").exists())
                self.assertEqual([args[0] for args in probe], expected)
                if expected[-1] == "rm":
                    self.assertEqual(probe[-1][:-1], ["rm", "--volumes", "--force"] if stage else ["rm", "--volumes"])
                self.assertEqual({path: path.read_bytes() for path in paths}, original)
                self.assertNotIn(TOKEN, result.stdout + result.stderr)

        self.env["OFFLINE_DOCKER"] = "1"
        before = len(self.calls())
        offline = self.run_bootstrap(enrollment="")
        self.assertNotEqual(offline.returncode, 0)
        self.assertIn("existing Docker installation is unavailable", offline.stderr)
        self.assert_preserved_docker(before)
        self.assertEqual({path: path.read_bytes() for path in paths}, original)

    def test_docker_probe_uses_the_selected_local_endpoint(self):
        for endpoint, probed in (("unix:///run/operator/docker.sock", True), ("tcp://example.invalid:2376", False)):
            with self.subTest(endpoint=endpoint):
                self.fresh_sprite()
                self.env.update(DOCKER_FIXTURE_ENDPOINT=endpoint, EXISTING_DOCKER="1", DOCKER_SUPPORTED="1")
                result = self.run_bootstrap()
                self.assertEqual(result.returncode, 0, result.stderr)
                calls = [args for cmd, args in self.calls() if cmd == "docker" and args[0] == "--host"]
                if probed:
                    self.assertTrue(any(args[:3] == ["--host", endpoint, "start"] for args in calls))
                    self.assertEqual(self.setup_manifest()["toolchain"]["docker"], "external")
                else:
                    self.assertEqual(calls, [])
                    self.assertIn("Docker endpoint is not a local Unix socket", result.stdout)
                self.assert_preserved_docker(0)

    def test_managed_docker_checks_cover_the_effective_snapshot_mount_and_init_on_retry(self):
        self.env["DOCKER_SUPPORTED"] = "1"
        for setting, value, diagnostic, installs in (
            ("DOCKER_FILESYSTEM", "overlay", "requires an ext4 mount at /var/lib/docker", False),
            ("DOCKER_ROOT_ENTRY", "/var/lib/docker/volumes", "existing Docker installation is unavailable", False),
            ("DOCKER_SNAPSHOT_ROOT", "/var/lib/containerd/io.containerd.snapshotter.v1.overlayfs",
             "snapshot upperdir is outside /var/lib/docker", True),
            ("DOCKER_SNAPSHOT_FILESYSTEM", "overlay", "snapshot upperdir is not on ext4", True),
            ("DOCKER_PROBE_FAILURE", "init", "must start PostgreSQL with root docker-init as PID 1", True),
        ):
            with self.subTest(setting=setting):
                self.fresh_sprite()
                self.env[setting] = value
                for attempt in range(2 if installs else 1):
                    with self.subTest(attempt=attempt + 1):
                        before = len(self.calls())
                        result = self.run_bootstrap()
                        self.assertNotEqual(result.returncode, 0)
                        self.assertIn(diagnostic, result.stderr)
                        self.assertFalse(self.registrations())
                        self.assertFalse(any(cmd == "sprite-env" and args[:2] == ["checkpoints", "create"]
                                             for cmd, args in self.calls()[before:]))
                        self.assertFalse((self.root / "probe-container").exists())
                        if attempt:
                            self.assert_preserved_docker(before)
                self.env.pop(setting)
                self.assertEqual((self.root / "docker.io.version").exists(), installs)

    def test_docker_launcher_created_during_bootstrap_is_preserved(self):
        operator_launcher = "#!/bin/bash\nexec dockerd --data-root /operator/docker\n"
        self.env.update(DOCKER_SUPPORTED="1", DOCKER_OPERATOR_LAUNCHER=operator_launcher.rstrip("\n"))
        result = self.run_bootstrap()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("could not create the Docker launcher", result.stderr)
        launcher = self.home / ".local/lib/detent-sprite-runner/start-docker"
        self.assertEqual(launcher.read_bytes(), operator_launcher.encode())
        self.assertEqual(launcher.stat().st_mode & 0o777, 0o600)
        self.assertFalse((self.root / "service-detent-docker.json").exists())
        self.assertFalse(self.registrations())

    def test_postgresql_repository_candidates_and_partial_installation(self):
        cases = (
            ("older image", {"postgresql-client-17": "17.10-0ubuntu0.25.10.1", "postgresql-17": "17.10-0ubuntu0.25.10.1"}, "17", None),
            ("updated revision", {"postgresql-client-17": "17.11-0ubuntu0.25.10.2", "postgresql-17": "17.11-0ubuntu0.25.10.2"}, "17", None),
            ("resolute", {"postgresql-client-18": "18.6-0ubuntu0.26.04.1", "postgresql-18": "18.6-0ubuntu0.26.04.1"}, "18", None),
            ("prefer newer client", {"postgresql-client-17": "17.10", "postgresql-17": "17.10", "postgresql-client-18": "18.6", "postgresql-18": "18.6"}, "18", None),
            ("no compatible package", {}, None, "configured APT repositories"),
            ("missing server package", {"postgresql-client-18": "18.6"}, None, "configured APT repositories"),
            ("install fails", {"postgresql-client-18": "18.6", "postgresql-18": "18.6"}, None, "PSQL_INSTALL_FAIL"),
            ("package lacks executable", {"postgresql-client-18": "18.6", "postgresql-18": "18.6"}, None, "PSQL_BINARY_MISSING"),
            ("server lacks initdb", {"postgresql-client-18": "18.6", "postgresql-18": "18.6"}, None, "PG_INITDB_MISSING"),
        )
        link = self.home / ".local/bin/psql"
        for name, candidates, major, failure in cases:
            with self.subTest(name=name):
                for package in ("postgresql-client-17", "postgresql-client-18", "postgresql-17", "postgresql-18"):
                    (self.root / (package + ".version")).unlink(missing_ok=True)
                    shutil.rmtree(self.root / package, ignore_errors=True)
                shutil.rmtree(self.root / "usr", ignore_errors=True)
                link.unlink(missing_ok=True)
                link.symlink_to(self.root / "absent/psql")
                self.env["PSQL_CANDIDATES"] = json.dumps(candidates)
                for flag in ("PSQL_INSTALL_FAIL", "PSQL_BINARY_MISSING", "PG_INITDB_MISSING", "PG_POSTGRES_MISSING"):
                    self.env.pop(flag, None)
                if failure and failure.startswith(("PSQL_", "PG_")):
                    self.env[failure] = "1"
                before = len(self.registrations())
                result = self.run_bootstrap()
                self.assertNotIn(TOKEN, result.stdout + result.stderr)
                if failure:
                    self.assertNotEqual(result.returncode, 0)
                    if failure == "PSQL_INSTALL_FAIL":
                        self.assertEqual(result.returncode, 100)
                        self.assertIn("E: Failed to fetch", result.stderr)
                        self.assertIn("Last completed step: GitHub CLI, ripgrep and fd installed.", result.stderr)
                    if failure == "configured APT repositories":
                        self.assertTrue(link.is_symlink())
                    elif failure == "PG_INITDB_MISSING":
                        self.assertTrue(link.is_symlink())
                        self.assertIn("did not install an executable initdb", result.stderr)
                    else:
                        self.assertFalse(link.is_symlink())
                    self.assertEqual(len(self.registrations()), before)
                    if failure == "configured APT repositories":
                        self.assertIn(failure, result.stderr)
                    continue
                self.assertEqual(result.returncode, 0, result.stderr)
                package = "postgresql-client-" + major
                server_package = "postgresql-" + major
                binary = self.root / package / "bin/psql"
                initdb = self.root / "usr/lib/postgresql" / major / "bin/initdb"
                postgres = self.root / "usr/lib/postgresql" / major / "bin/postgres"
                self.assertEqual(link.resolve(), binary.resolve())
                self.assertEqual((self.root / (package + ".version")).read_text(), candidates[package])
                self.assertEqual((self.root / (server_package + ".version")).read_text(), candidates[server_package])
                self.assertTrue(initdb.is_file())
                self.assertTrue(postgres.is_file())
                launcher = (self.home / ".local/lib/detent-sprite-runner/start").read_text()
                self.assertIn(f"export PATH=/usr/lib/postgresql/{major}/bin:", launcher)
                before = len(self.calls())
                rerun = self.run_bootstrap(enrollment="")
                self.assertEqual(rerun.returncode, 0, rerun.stderr)
                self.assertFalse(any(command == "apt-get" and args[:1] == ["install"] for command, args in self.calls()[before:]))
                binary.unlink()
                initdb.unlink()
                repair = self.run_bootstrap(enrollment="")
                self.assertEqual(repair.returncode, 0, repair.stderr)
                self.assertTrue(link.is_file())
                self.assertEqual(link.resolve(), binary.resolve())
                self.assertTrue(initdb.is_file())

    def test_launcher_drops_dac_capabilities_with_setpriv_and_falls_back(self):
        result = self.run_bootstrap()
        self.assertEqual(result.returncode, 0, result.stderr)
        launcher = self.home / ".local/lib/detent-sprite-runner/start"
        launcher_text = launcher.read_text()
        self.assertIn("export PATH=/usr/lib/postgresql/17/bin:", launcher_text)
        self.assertIn("--inh-caps=-dac_override,-dac_read_search --ambient-caps=-dac_override,-dac_read_search --bounding-set=-dac_override,-dac_read_search --", launcher_text)

        setpriv = self.fake_bin / "setpriv"
        setpriv.write_text(
            "#!/usr/bin/env bash\n"
            "set -euo pipefail\n"
            "if [[ -n ${SETPRIV_FAIL:-} ]]; then exit 1; fi\n"
            + shlex.quote(sys.executable) + " -S -c " + shlex.quote(PYTHON_LOG) + ' "$0" "$@"\n'
            "while [[ $# -gt 0 ]]; do\n"
            "    if [[ $1 == -- ]]; then shift; break; fi\n"
            "    shift\n"
            "done\n"
            'exec "$@"\n'
        )
        setpriv.chmod(0o755)
        try:
            before = len(self.calls())
            wrapped = subprocess.run(["bash", str(launcher)], env=self.env, text=True, capture_output=True, timeout=20)
            self.assertEqual(wrapped.returncode, 0, wrapped.stderr)
            calls = self.calls()[before:]
            expected_caps = [
                "--inh-caps=-dac_override,-dac_read_search",
                "--ambient-caps=-dac_override,-dac_read_search",
                "--bounding-set=-dac_override,-dac_read_search",
                "--",
            ]
            self.assertIn(["setpriv", expected_caps + ["true"]], calls)
            self.assertIn([
                "setpriv",
                expected_caps + [
                    str(self.home / ".local/bin/detent"),
                    "--config",
                    str(self.home / ".config/detent-runner/global.yaml"),
                    "--headless",
                ],
            ], calls)
            self.assertIn(["detent", ["--config", str(self.home / ".config/detent-runner/global.yaml"), "--headless"]], calls)

            self.env["SETPRIV_FAIL"] = "1"
            before = len(self.calls())
            fallback = subprocess.run(["bash", str(launcher)], env=self.env, text=True, capture_output=True, timeout=20)
            del self.env["SETPRIV_FAIL"]
            self.assertEqual(fallback.returncode, 0, fallback.stderr)
            fallback_calls = self.calls()[before:]
            self.assertFalse(any(cmd == "setpriv" for cmd, _ in fallback_calls))
            self.assertIn(["detent", ["--config", str(self.home / ".config/detent-runner/global.yaml"), "--headless"]], fallback_calls)
        finally:
            setpriv.unlink(missing_ok=True)
            self.env.pop("SETPRIV_FAIL", None)

    def setup_manifest(self):
        return json.loads((self.home / ".local/lib/detent-sprite-runner/setup-manifest.json").read_text())

    def fresh_sprite(self):
        shutil.rmtree(self.home)
        bundled = self.home / ".local/bin"
        bundled.mkdir(parents=True)
        (bundled / "codex").symlink_to(self.fake_bin / "codex")
        for state in ("calls.jsonl", "tokens.txt", "chromium-ready", "postgresql-client-17.version", "postgresql-17.version", "docker.io.version"):
            (self.root / state).unlink(missing_ok=True)
        for service in self.root.glob("service-*.json"):
            service.unlink()
        shutil.rmtree(self.root / "postgresql-client-17", ignore_errors=True)
        shutil.rmtree(self.root / "usr", ignore_errors=True)

    def test_setup_revision_is_recorded_credential_free_before_enrollment(self):
        result = self.run_bootstrap()
        self.assertEqual(result.returncode, 0, result.stderr)
        manifest = self.setup_manifest()
        self.assertEqual(manifest.pop("revision"), setup_revision(manifest))
        self.assertTrue(manifest["toolchain"].pop("os"))
        self.assertEqual(manifest, {
            "schema": 1,
            "platform": "linux/amd64",
            "bootstrap": "v0.117.41",
            "toolchain": {"claude": "2.1.289", "codex": "0.160.0", "docker": "unavailable", "fd": "10.3.0", "gh": "2.101.0",
                          "go": "1.26.6", "node": "24.11.1", "npm": "11.6.2", "playwright": "1.63.0", "psql": "17.10-0ubuntu0.25.10.1", "rg": "15.2.0", "yaml": "2.8.3"},
            "caches": ["go-build", "go-mod", "npm"],
        })
        text = json.dumps(manifest)
        self.assertNotIn(TOKEN, text)
        self.assertNotIn("identity", text)
        self.assertNotIn(str(self.home), text)
        calls = self.calls()
        written = next(i for i, (command, args) in enumerate(calls) if command == "node" and args[1:3] == ["setup-manifest", "write"])
        registered = next(i for i, (command, args) in enumerate(calls) if command == "detent" and args[:3] == ["hub", "runner", "register"])
        self.assertLess(written, registered)
        self.assertIn("(recovery only)", " ".join(next(args for command, args in calls if command == "sprite-env" and args[:2] == ["checkpoints", "create"])))
        self.assertNotIn("cannot reproduce", result.stderr)

    def test_reports_manual_customizations_the_setup_cannot_reproduce(self):
        (self.home / ".local/bin/custom-tool").write_text("#!/bin/sh\n")
        module = self.home / ".local/share/detent-runner/npm/lib/node_modules"
        (module / "left-pad").mkdir(parents=True)
        (module / "@example/private-tool").mkdir(parents=True)
        result = self.run_bootstrap()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.setup_manifest()["unreproducible"], ["bin/custom-tool", "npm/@example/private-tool", "npm/left-pad"])
        self.assertIn("cannot reproduce", result.stderr)
        for entry in ("bin/custom-tool", "npm/@example/private-tool", "npm/left-pad"):
            self.assertIn(entry, result.stderr)

    def test_reproduces_setup_revision_without_seed(self):
        seed = self.run_bootstrap()
        self.assertEqual(seed.returncode, 0, seed.stderr)
        declared = self.root / "declared-setup.json"
        shutil.copyfile(self.home / ".local/lib/detent-sprite-runner/setup-manifest.json", declared)
        original = json.loads(declared.read_text())

        def declare(name, change, recompute=True):
            manifest = json.loads(json.dumps(original))
            change(manifest)
            if recompute:
                manifest["revision"] = setup_revision(manifest)
            path = self.root / (name + "-setup.json")
            path.write_text(json.dumps(manifest))
            return path

        cases = (
            ("seed unavailable", declared, (), {}, None),
            ("platform mismatch", declared, (), {"FIXTURE_ARCH": "aarch64"}, "targets linux/amd64; this Sprite is linux/arm64"),
            ("bootstrap mismatch", declared, ("--version", "v0.117.42"), {}, "rerun with --version v0.117.41"),
            ("declared manual customization", declare("customized", lambda m: m.update(unreproducible=["bin/custom-tool"])), (), {}, "cannot reproduce: bin/custom-tool"),
            ("toolchain drift", declare("toolchain", lambda m: m["toolchain"].update(go="1.26.5")), (), {}, "does not reproduce the setup revision (toolchain.go)"),
            ("node runtime drift", declared, (), {"FIXTURE_NODE_VERSION": "v25.2.0", "FIXTURE_NPM_VERSION": "11.7.0"}, "does not reproduce the setup revision (toolchain.node, toolchain.npm)"),
            ("cache allowlist drift", declare("caches", lambda m: m.update(caches=["go-mod"])), (), {}, "does not reproduce the setup revision (caches)"),
            ("tampered pin", declare("tampered", lambda m: m["toolchain"].update(go="1.26.5"), recompute=False), (), {}, "(revision, toolchain.go)"),
            ("reordered declaration", declare("reordered", lambda m: m.update(toolchain=dict(reversed(m["toolchain"].items())), caches=m["caches"][::-1]), recompute=False), (), {}, None),
        )
        for name, path, extra, env, failure in cases:
            with self.subTest(name=name):
                self.fresh_sprite()
                for key, value in env.items():
                    self.env[key] = value
                try:
                    result = self.run_bootstrap(extra=("--setup-manifest", str(path), *extra))
                finally:
                    for key in env:
                        del self.env[key]
                self.assertNotIn(TOKEN, result.stdout + result.stderr)
                if failure:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(failure, result.stderr)
                    self.assertIn("--setup-manifest " + str(path).replace(" ", "\\ "), result.stderr)
                    self.assertEqual(self.registrations(), [])
                    self.assertFalse((self.home / ".config/detent-runner/identity.json").exists())
                    continue
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(self.setup_manifest(), original)
                self.assertEqual(len(self.registrations()), 1)
        self.fresh_sprite()
        (self.home / ".local/bin/custom-tool").write_text("#!/bin/sh\n")
        customized = self.run_bootstrap(extra=("--setup-manifest", str(declared)))
        self.assertNotEqual(customized.returncode, 0)
        self.assertIn("manual customizations outside the setup revision: bin/custom-tool", customized.stderr)
        self.assertEqual(self.registrations(), [])

    def test_cache_repair_respects_the_configured_workspace_root(self):
        first = self.run_bootstrap()
        self.assertEqual(first.returncode, 0, first.stderr)
        config = self.home / ".config/detent-runner/global.yaml"
        original = config.read_text()
        job = self.home / "go/pkg/mod/job-data"
        job.mkdir(parents=True)
        for root, failure in (("~/go/pkg/mod", True), ("~/go", False)):
            with self.subTest(root=root):
                config.write_text(original + f"workspace_root: {root}\n")
                rerun = self.run_bootstrap(extra=("--workspace-root", str(self.home / root[2:])), enrollment="")
                self.assertTrue(job.exists())
                self.assertNotIn(["go", ["clean", "-modcache"]], self.calls())
                if failure:
                    self.assertNotEqual(rerun.returncode, 0)
                    self.assertIn("native cache go-mod overlaps a credential, identity or job location", rerun.stderr)
                else:
                    self.assertEqual(rerun.returncode, 0, rerun.stderr)
                    self.assertIn("go-mod=unmanaged", rerun.stdout)

    def test_native_caches_are_optional_allowlisted_and_rebuilt(self):
        cache = self.root / "caches"

        def corrupt(path, entry):
            path.mkdir(parents=True, exist_ok=True)
            (path / entry).write_text("partial")

        cases = (
            ("cold", {}, None, "go-build=cold, go-mod=cold, npm=cold", []),
            ("warm", {}, lambda: [(self.home / p).mkdir(parents=True) for p in (".cache/go-build/README", "go/pkg/mod/cache", ".npm/_cacache")],
             "go-build=warm, go-mod=warm, npm=warm", []),
            ("corrupt module cache", {}, lambda: corrupt(self.home / "go/pkg/mod", "partial"), "go-mod=unverified", []),
            ("config file in home", {}, None, "go-build=cold", []),
            ("corrupt npm cache", {}, lambda: corrupt(self.home / ".npm", "_logs"), "npm=rebuilt", [["npm", ["cache", "verify"]]]),
            ("cache is a file", {"GOCACHE": str(cache / "go-build")}, lambda: cache.mkdir() or (cache / "go-build").write_text("x"), "native cache go-build is not a directory", []),
            ("operator override", {"GOMODCACHE": str(cache / "mod")}, lambda: corrupt(cache / "mod", "partial"), "go-mod=unmanaged", []),
            ("override at default path", {"GOMODCACHE": str(self.home / "go/pkg/mod")}, lambda: corrupt(self.home / "go/pkg/mod", "partial"), "go-mod=unmanaged", []),
            ("npm cache named off", {"npm_config_cache": "off"}, None, "npm=cold", []),
            ("uppercase npm override", {"NPM_CONFIG_CACHE": str(self.home / ".npm")}, lambda: corrupt(self.home / ".npm", "_logs"), "npm=unmanaged", []),
            ("npm cache inside credentials", {"NPM_CONFIG_CACHE": str(self.home / ".ssh/npm")}, None, "native cache npm overlaps a credential", []),
            ("go cache disabled", {"GOCACHE": "off"}, None, "go-build=disabled", []),
            ("provider login", {"GOMODCACHE": str(self.home / ".config/gh/mod")}, None, "native cache go-mod overlaps a credential", []),
            ("relocated GitHub login", {"GH_CONFIG_DIR": str(self.home / "go/pkg/mod")}, lambda: corrupt(self.home / "go/pkg/mod", "hosts.yml"), "native cache go-mod overlaps a credential", []),
            ("parent segments", {"GOMODCACHE": str(self.home / "tmp/../.ssh")}, lambda: corrupt(self.home / ".ssh", "id_ed25519"), "native cache go-mod overlaps a credential", []),
            ("symlinked credential", {"GOCACHE": str(cache / "link")}, lambda: cache.mkdir() or (self.home / ".codex").mkdir() or (cache / "link").symlink_to(self.home / ".codex"), "native cache go-build overlaps a credential", []),
            ("whole home", {"GOCACHE": str(self.home)}, None, "native cache go-build overlaps a credential", []),
            ("runner identity", {"npm_config_cache": str(self.home / ".config/detent-runner")}, None, "native cache npm overlaps a credential", []),
            ("workspace root inside cache", {"GOMODCACHE": str(self.home / "detent-runner")}, None, "native cache go-mod overlaps a credential, identity or job location", []),
        )
        for name, env, prepare, expected, repairs in cases:
            with self.subTest(name=name):
                self.fresh_sprite()
                shutil.rmtree(cache, ignore_errors=True)
                if prepare:
                    prepare()
                self.env.update(env)
                try:
                    result = self.run_bootstrap(extra=("--config", str(self.home / "global.yaml")) if name == "config file in home" else ())
                finally:
                    for key in env:
                        del self.env[key]
                for repair in repairs:
                    self.assertIn(repair, self.calls())
                if name == "relocated GitHub login":
                    self.assertTrue((self.home / "go/pkg/mod/hosts.yml").exists())
                if name == "parent segments":
                    self.assertTrue((self.home / ".ssh/id_ed25519").exists())
                if "overlaps" in expected or "not a directory" in expected:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(expected, result.stderr)
                    self.assertIn("nothing was enrolled" if "overlaps" in expected else "move it aside", result.stderr)
                    self.assertEqual(self.registrations(), [])
                    continue
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(expected, result.stdout)
                self.assertFalse(any(command in ("go", "npm") and args[:1] in (["clean"], ["cache"]) for command, args in self.calls() if [command, args] not in repairs))

    def test_installation_checkpoint_precedes_signing_key_setup(self):
        gh_hosts = self.home / ".config/gh/hosts.yml"
        gh_hosts.parent.mkdir(parents=True, exist_ok=True)
        gh_hosts.write_text("github.com:\n  user: example\n")
        result = self.run_bootstrap()
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = self.calls()
        checkpoint_idx = next(
            i for i, (name, args) in enumerate(calls)
            if name == "sprite-env" and args[:2] == ["checkpoints", "create"]
        )
        signing_indices = [
            i for i, (name, args) in enumerate(calls)
            if name == "detent" and args[:3] == ["hub", "runner", "setup-signing"]
        ]
        self.assertTrue(signing_indices, f"expected setup-signing invocation in calls: {calls}")
        self.assertLess(checkpoint_idx, signing_indices[0], "installation checkpoint must be created before per-Sprite signing key setup")
        self.assertFalse((self.home / ".ssh/detent_signing_ed25519").exists())


def setup_revision(manifest):
    canonical = {"schema": manifest["schema"], "platform": manifest["platform"], "bootstrap": manifest["bootstrap"],
                 "toolchain": dict(sorted(manifest["toolchain"].items())), "caches": sorted(set(manifest["caches"]))}
    return hashlib.sha256(json.dumps(canonical, separators=(",", ":")).encode()).hexdigest()


if __name__ == "__main__":
    unittest.main()

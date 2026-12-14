#!/usr/bin/env python3
import pathlib
import subprocess
import tempfile
import unittest


SCRIPT = pathlib.Path(__file__).resolve().parent / "deploy-from-ci.sh"


class DeployFromCIPostgresSchemaTests(unittest.TestCase):
    def run_prepare(
        self,
        *,
        cutover: bool = True,
        candidate_schema: str = "20261204181253 1 1 20261204181253 "
        + "a" * 64
        + " "
        + "b" * 64
        + " "
        + "c" * 64
        + " "
        + "a" * 64
        + " true",
        rollback_known: bool = True,
        rollback_version: str = "20261204181253",
        rollback_fingerprint: str = "a" * 64,
        migration_env_content: str | None = None,
        migrate_exit_code: int = 0,
    ) -> tuple[subprocess.CompletedProcess[str], pathlib.Path, pathlib.Path]:
        tmp = pathlib.Path(tempfile.mkdtemp(prefix="deploy-ci-test-"))
        self.addCleanup(lambda: subprocess.run(["rm", "-rf", str(tmp)], check=False))

        state_dir = tmp / "state"
        state_dir.mkdir()
        if cutover:
            (state_dir / "POSTGRES_CUTOVER").write_text('{"backend":"postgres"}\n')

        log_path = tmp / "migrate.log"
        sudo_log_path = tmp / "sudo.log"
        bin_dir = tmp / "bin"
        bin_dir.mkdir()
        sudo_stub = bin_dir / "sudo"
        sudo_stub.write_text(
            "#!/bin/bash\n"
            "set -eu\n"
            f'printf "SUDO:%s\\n" "$*" >> "{sudo_log_path}"\n'
            "while [ $# -gt 0 ]; do\n"
            '  case "$1" in\n'
            "    -n) shift ;;\n"
            "    --preserve-env=*) shift ;;\n"
            "    -u) shift 2 ;;\n"
            "    --) shift; break ;;\n"
            "    *) break ;;\n"
            "  esac\n"
            "done\n"
            'exec "$@"\n'
        )
        sudo_stub.chmod(0o755)

        release = tmp / "detent-candidate"
        release.write_text(
            "#!/bin/bash\n"
            f'printf "%s\\n" "$@" > "{log_path}"\n'
            f'printf "ENV_PW=%s\\n" "${{DETENT_MIGRATION_PASSWORD:-}}" >> "{log_path}"\n'
            f"exit {migrate_exit_code}\n"
        )
        release.chmod(0o755)

        migration_env = tmp / "migration.env"
        if migration_env_content is not None:
            migration_env.write_text(migration_env_content)
            migration_env.chmod(0o600)

        harness = f"""
set -euo pipefail
export PATH="{bin_dir}:$PATH"
source "{SCRIPT}"
NAME=detent-hub
STATE="{state_dir}"
release="{release}"
short="deadbeef1"
POSTGRES_MIGRATION_ENV="{migration_env}"
rollback_schema_known={str(rollback_known).lower()}
rollback_platform_applicable=true
rollback_hub_applicable=true
rollback_platform_schema_version="{rollback_version}"
rollback_platform_schema_fingerprint="{rollback_fingerprint}"
rollback_schema_version="{rollback_version}"
rollback_schema_fingerprint="{rollback_fingerprint}"
binary_schema() {{
  printf '%s\\n' "{candidate_schema}"
}}
prepare_postgres_schema
"""
        proc = subprocess.run(
            ["bash", "-c", harness],
            text=True,
            capture_output=True,
            check=False,
        )
        return proc, log_path, sudo_log_path

    def test_matching_schema_skips_migration(self) -> None:
        proc, log_path, _ = self.run_prepare()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertFalse(log_path.exists())

    def test_pending_migration_without_migration_env_rejects_before_activation(self) -> None:
        proc, log_path, _ = self.run_prepare(
            rollback_version="20261204000001",
            rollback_fingerprint="0" * 64,
            migration_env_content=None,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("refusing activation before traffic switches", proc.stderr)
        self.assertFalse(log_path.exists())

    def test_pending_migration_with_migration_env_runs_migrate_postgres(self) -> None:
        env_text = (
            "DETENT_MIGRATION_HOST=db.example.invalid\n"
            "DETENT_MIGRATION_PORT=5432\n"
            "DETENT_MIGRATION_DATABASE=detent\n"
            "DETENT_MIGRATION_USER=detent_migration_login\n"
            "DETENT_MIGRATION_PASSWORD=super-secret-migration-pass\n"
            "DETENT_MIGRATION_SSLMODE=verify-full\n"
        )
        proc, log_path, sudo_log_path = self.run_prepare(
            rollback_version="20261204000001",
            rollback_fingerprint="0" * 64,
            migration_env_content=env_text,
            migrate_exit_code=0,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        logged = log_path.read_text().splitlines()
        self.assertEqual(
            logged[:-1],
            [
                "hub",
                "migrate-postgres",
                "--host",
                "db.example.invalid",
                "--port",
                "5432",
                "--database",
                "detent",
                "--user",
                "detent_migration_login",
                "--password-env",
                "DETENT_MIGRATION_PASSWORD",
                "--sslmode",
                "verify-full",
            ],
        )
        self.assertEqual(logged[-1], "ENV_PW=super-secret-migration-pass")
        self.assertNotIn("super-secret-migration-pass", " ".join(logged[:-1]))
        sudo_calls = sudo_log_path.read_text().splitlines()
        self.assertTrue(
            any(
                "--preserve-env=DETENT_MIGRATION_PASSWORD -u detent-hub -- " in line
                and "hub migrate-postgres" in line
                and "super-secret-migration-pass" not in line
                for line in sudo_calls
            ),
            sudo_calls,
        )

    def test_failed_migration_rejects_before_activation(self) -> None:
        env_text = (
            "DETENT_MIGRATION_HOST=db.example.invalid\n"
            "DETENT_MIGRATION_PORT=5432\n"
            "DETENT_MIGRATION_DATABASE=detent\n"
            "DETENT_MIGRATION_USER=detent_migration_login\n"
            "DETENT_MIGRATION_PASSWORD=super-secret-migration-pass\n"
            "DETENT_MIGRATION_SSLMODE=verify-full\n"
        )
        proc, _, _ = self.run_prepare(
            rollback_version="20261204000001",
            rollback_fingerprint="0" * 64,
            migration_env_content=env_text,
            migrate_exit_code=1,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("PostgreSQL schema migration failed", proc.stderr)


if __name__ == "__main__":
    unittest.main()

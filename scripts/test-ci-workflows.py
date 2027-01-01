#!/usr/bin/env python3
"""Regression contracts for CI routing, publication authority and deployment guards.

Run with PyYAML 6.0.3 (CI installs the exact version in a disposable venv).
These checks intentionally span workflow boundaries that actionlint cannot
prove: required rollup coverage, trigger inputs, tested artifact handoff and
GitHub's queue property (not yet recognized by actionlint 1.7.12).
"""
import copy
import fnmatch
import http.server
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path

import yaml

sys.dont_write_bytecode = True

ROOT = Path(__file__).resolve().parent.parent


def workflow(name):
    return yaml.load((ROOT / ".github/workflows" / name).read_text(), Loader=yaml.BaseLoader)


CI = workflow("ci.yml")


def matches(path, glob):
    """A path glob as far as frontend/outside-inputs.txt uses it: * doesn't cross a slash."""
    return re.fullmatch("[^/]*".join(map(re.escape, glob.split("*"))), path) is not None


SPEC = importlib.util.spec_from_file_location("deploy_guard", ROOT / "scripts/check-deploy-environment.py")
GUARD = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(GUARD)


class WorkflowContracts(unittest.TestCase):
    def test_service_images_match_across_manifests_and_go_helpers(self):
        compose = yaml.safe_load((ROOT / "docker-compose.yml").read_text())["services"]
        values = yaml.safe_load((ROOT / "deploy/helm/fishhawk/values.yaml").read_text())
        pairs = {
            "postgres": values["postgres"]["image"],
            "rustfs": values["rustfs"]["image"],
            "s3-init": values["rustfs"]["bootstrapImage"],
            "jaeger": values["jaeger"]["image"],
        }
        for service, image in pairs.items():
            with self.subTest(service=service):
                self.assertEqual(compose[service]["image"], image)

        # Dependabot updates manifests; these Go consumers must move with them.
        helpers = {
            "postgres": ["backend/internal/pgtest/pgtest.go",
                         "backend/internal/postgres/postgres_test.go",
                         "directory/internal/store/testdb_test.go",
                         "runner/internal/gateiso/service.go"],
            "rustfs": ["backend/internal/tracestore/s3_test.go"],
        }
        for service, paths in helpers.items():
            expected = compose[service]["image"]
            prefix = expected.rsplit(":", 1)[0]
            for path in paths:
                with self.subTest(service=service, path=path):
                    images = re.findall(r'"(' + re.escape(prefix) + r':[A-Za-z0-9_][A-Za-z0-9_.-]*)"', (ROOT / path).read_text())
                    self.assertTrue(images, f"{path}: service image missing")
                    self.assertEqual(set(images), {expected})

    def test_pnpm_lockfiles_preserve_security_graph(self):
        # GitHub cannot detect dependencies in pnpm's two-document lockfiles:
        # https://docs.github.com/en/code-security/reference/supply-chain-security/supported-ecosystems-and-repositories#pnpm
        for project in ("frontend", "site"):
            with self.subTest(project=project):
                directory = ROOT / project
                manifest = json.loads((directory / "package.json").read_text())
                settings = yaml.safe_load((directory / "pnpm-workspace.yaml").read_text())
                documents = list(yaml.safe_load_all((directory / "pnpm-lock.yaml").read_text()))
                self.assertEqual(len(documents), 1, "GitHub alerts require a single-document lockfile")
                self.assertTrue(documents[0]["importers"]["."]["dependencies"])
                self.assertEqual(settings["pmOnFail"], "ignore")
                self.assertEqual(manifest["engines"]["pnpm"], manifest["packageManager"].removeprefix("pnpm@"))

    def test_validation_is_required_and_publication_is_downstream(self):
        self.assertIn("github.run_id", CI["concurrency"]["group"])
        self.assertIn("pull_request", CI["concurrency"]["group"])
        jobs = CI["jobs"]
        validators = set(jobs) - {"ci-pass", "publish-backend", "publish-gate"}
        self.assertEqual(set(jobs["ci-pass"]["needs"]), validators)
        self.assertNotIn("if", jobs["repository-checks"])
        commands = "\n".join(step.get("run", "") for step in jobs["repository-checks"]["steps"])
        self.assertIn("scripts/test verify --no-tests", commands)
        fact_steps = [step for step in jobs["repository-checks"]["steps"]
                      if step.get("run") == "scripts/check-skill-facts"]
        self.assertEqual(1, len(fact_steps), "strict skill-fact check must feed required CI")
        self.assertNotIn("if", fact_steps[0])
        self.assertNotIn("continue-on-error", fact_steps[0])
        self.assertIn("command -v zsh", commands)
        install_zsh, = (s["run"] for s in jobs["repository-checks"]["steps"]
                        if "command -v zsh" in s.get("run", ""))
        shim_install, = (s for s in jobs["go-test"]["steps"] if s.get("run") == install_zsh)
        self.assertEqual(shim_install["if"], "matrix.leg == 'backend-rest'")
        self.assertIn('scripts/check-review-prompt-eval --base "$BASE_SHA"', commands)
        for job in ["publish-backend", "publish-gate"]:
            self.assertIn("ci-pass", jobs[job]["needs"])
            self.assertIn("needs.ci-pass.result == 'success'", jobs[job]["if"])
            self.assertIn("github.event_name == 'push'", jobs[job]["if"])
            self.assertIn("github.ref == 'refs/heads/main'", jobs[job]["if"])

    def test_non_source_inputs_do_not_bypass_relevant_checks(self):
        filter_step = next(s for s in CI["jobs"]["detect"]["steps"] if s.get("id") == "filter")
        filters = yaml.load(filter_step["with"]["filters"], Loader=yaml.BaseLoader)
        cases = {
            "go": ["backend/internal/spec/schemas/workflow-v2.schema.json",
                   "docs/spec/workflow-v2.schema.json", "backend/internal/postgres/migrations/new.sql",
                   "scripts/sync-schemas", "scripts/test-check-coverage", "docs/api/v0.openapi.yaml",
                   "docs/adr/index.json", ".fishhawk/workflows.yaml", "newmodule/go.mod"],
            "docker": ["pricing/pricing.go", "credstore/store.go", "redaction/redact.go",
                       "directory/directory.go", "backend/Dockerfile", "newmodule/go.mod"],
            "site": ["site/pnpm-lock.yaml", "site/src/content/docs/reference/api.md"],
            "helm": ["deploy/helm/fishhawk/values.yaml", "scripts/test-helm-render"],
            "infra": ["infra/terraform/iam.tf", ".github/workflows/infra-apply.yml"],
            "gate-image": ["deploy/gate-image/Dockerfile", ".github/workflows/gate-image-publish.yml",
                           "frontend/package.json", "frontend/pnpm-lock.yaml",
                           "frontend/pnpm-workspace.yaml",
                           "scripts/check-frontend", "scripts/verify-change"],
        }
        for lane, paths in cases.items():
            for path in paths:
                with self.subTest(lane=lane, path=path):
                    self.assertTrue(any(fnmatch.fnmatchcase(path, glob) for glob in filters[lane]))
        # A routine module dependency bump still gets static pin validation,
        # but must not rebuild both toolchain images.
        self.assertFalse(any(fnmatch.fnmatchcase("backend/go.mod", glob) for glob in filters["gate-image"]))

    def test_files_the_frontend_checks_read_start_them(self):
        filter_step = next(s for s in CI["jobs"]["detect"]["steps"] if s.get("id") == "filter")
        ts = yaml.load(filter_step["with"]["filters"], Loader=yaml.BaseLoader)["ts"]
        own = ["frontend/**", ".github/workflows/ci.yml"]
        listed = [line for line in (ROOT / "frontend/outside-inputs.txt").read_text().splitlines()
                  if line and not line.startswith("#")]
        self.assertEqual(sorted(ts), sorted(own + listed),
                         "ci.yml's ts filter must list the files of frontend/outside-inputs.txt")
        for path, wanted in {
            ".editorconfig": True,
            ".gitignore": True,
            "backend/internal/audit/categories.go": True,
            "backend/internal/captainrequest/testdata/render/action.txt.golden": True,
            "docs/spec/plan-standard-v1.schema.json": True,
            "testdata/wire/attention_list.json": True,
            "backend/internal/audit/audit.go": False,
            "backend/internal/captainrequest/testdata/render/action.md.golden": False,
            "docs/spec/workflow-v2.schema.json": False,
            "testdata/policy/agent-instruction-paths.json": False,
            "testdata/wire/nested/attention_list.json": False,
        }.items():
            with self.subTest(path=path):
                self.assertEqual(any(matches(path, glob) for glob in ts), wanted)

    def test_test_matrix_matches_partition_authority(self):
        legs = subprocess.check_output([str(ROOT / "scripts/ci-test-leg"), "--list"], text=True).split()
        self.assertEqual(CI["jobs"]["go-test"]["strategy"]["matrix"]["leg"], legs)
        for part in "abcd":
            self.assertIn(f"backend-server-{part}", legs)
        self.assertIn("backend-mcp", legs)

    def test_partition_check_requires_every_part_of_a_split_package(self):
        # #5802, #6731: a missing part would silently drop its tests, and a letter
        # in two parts would run them twice. Mutate a copy of the script in a small fixture workspace.
        # The letters are in scripts/test (#5802), so both files are one text here.
        border = "\n# --- scripts/test ---\n"
        source = border.join((ROOT / "scripts" / name).read_text() for name in ("ci-test-leg", "test"))

        def replace(old, new):
            self.assertEqual(source.count(old), 1, old)
            return source.replace(old, new)

        server = "backend ./internal/server is split with args"
        runner = "runner ./cmd/fishhawk-runner is split with args"
        cases = {
            "unchanged": (source, None),
            "server part a dropped": (replace('LEGS="backend-mcp backend-server-a ', 'LEGS="backend-mcp '), server),
            "server part b dropped": (replace(" backend-server-b backend-server-c ", " backend-server-c "), server),
            "server rest dropped": (replace(" backend-server-d backend-storage", " backend-storage"), server),
            "server letter in two parts": (replace("SERVER_B='BCT-V'", "SERVER_B='ABCT-V'"), server),
            "server letter skipped but not run": (replace("|-skip ^Test[$SERVER_A", "|-skip ^Test[X$SERVER_A"), server),
            "server letter run but not skipped": (replace("$SERVER_A$SERVER_B$SERVER_C]", "$SERVER_A$SERVER_B]"), server),
            "server regex of another form": (replace("|-run ^Test[$SERVER_A]|", "|-run ^Test[$SERVER_A]x|"), server),
            "server semicolon after the rest": (replace("$SERVER_A$SERVER_B$SERVER_C]|", "$SERVER_A$SERVER_B$SERVER_C];|"), server),
            "server falling range": (replace("SERVER_C='D-M'", "SERVER_C='M-D'"), server),
            "server lowercase letter": (replace("SERVER_B='BCT-V'", "SERVER_B='BCT-Va'"), server),
            "server negated class": (replace("SERVER_A='AN-R'", "SERVER_A='^AN-R'"), server),
            "server rest twice": (replace(" backend-server-d backend-storage", " backend-server-d backend-server-d backend-storage"), server),
            "server other prefix": (replace("-run ^Test[$SERVER_A]", "-run ^Tes[$SERVER_A]"), server),
            "another spelling of a filter": (replace('"backend||./internal/mcpserver"', '"backend|-test.run=^TestX|./internal/mcpserver"'),
                                             "backend ./internal/mcpserver has args [-test.run=^TestX]"),
            "a second filter behind a tab": (source.replace("$RUNNER_SPLIT|", "$RUNNER_SPLIT\t-skip=^TestX|"),
                                             "runner ./cmd/fishhawk-runner has args [-run ^TestRun\t-skip=^TestX]"),
            "runner split on subtests": (source.replace("$RUNNER_SPLIT|", "$RUNNER_SPLIT/x|"),
                                         "runner ./cmd/fishhawk-runner has args [-run ^TestRun/x]"),
            "server rest unfiltered": (replace("|-skip ^Test[$SERVER_A$SERVER_B$SERVER_C]|", "||"), server),
            "runner half dropped": (replace(" runner-main-b rest", " rest"), runner),
        }
        packages = {
            "backend": ["internal/mcpserver", "internal/server", "internal/postgres",
                        "internal/integration/mcp", "cmd/fishhawk-mcp-shim", "internal/other"],
            "runner": ["cmd/fishhawk-runner", "internal/other"],
        }
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            (root / "scripts").mkdir()
            (root / "go.work").write_text("go 1.21\n\nuse (\n\t./backend\n\t./runner\n)\n")
            for module, dirs in packages.items():
                for name in dirs:
                    (root / module / name).mkdir(parents=True)
                    (root / module / name / "p.go").write_text("package p\n")
                (root / module / "go.mod").write_text(f"module example.com/{module}\n\ngo 1.21\n")
            script = root / "scripts/ci-test-leg"
            for name, (text, error) in cases.items():
                with self.subTest(name):
                    leg_text, test_text = text.split(border)
                    script.write_text(leg_text)
                    (root / "scripts/test").write_text(test_text)
                    result = subprocess.run(["bash", str(script), "--check-partition"],
                                            capture_output=True, text=True)
                    if error is None:
                        self.assertEqual(result.returncode, 0, result.stderr)
                    else:
                        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                        self.assertIn(error, result.stderr)

    def test_ci_pass_is_red_without_every_test_leg(self):
        # #6731: a failed or cancelled leg fails the go-test job; a leg that never
        # ran leaves no profiles, which fails go-coverage. CI Pass needs both.
        # It accepts skipped jobs, so what may skip these two is pinned here.
        jobs = CI["jobs"]
        rollup = jobs["ci-pass"]
        self.assertEqual(rollup["if"], "always()")
        self.assertLessEqual({"detect", "go-test", "go-coverage"}, set(rollup["needs"]))
        for job in ("go-test", "go-coverage"):
            self.assertEqual(jobs[job]["if"], "${{ needs.detect.outputs.go == 'true' }}")
        detect = jobs["detect"]
        self.assertNotIn("if", detect)
        # One more dependency could be skipped, and these jobs with it.
        self.assertNotIn("needs", detect)
        self.assertEqual(jobs["go-test"]["needs"], "detect")
        self.assertEqual(jobs["go-coverage"]["needs"], ["detect", "go-test"])
        self.assertEqual(detect["outputs"]["go"], "${{ steps.filter.outputs.go }}")
        path_filter, = (s for s in detect["steps"] if s.get("id") == "filter")
        self.assertNotIn("if", path_filter)
        for job in ("detect", "go-test", "go-coverage", "ci-pass"):
            self.assertNotIn("continue-on-error", jobs[job])
            self.assertNotIn("env", jobs[job])
            self.assertNotIn("defaults", jobs[job])
            for step in jobs[job]["steps"]:
                self.assertNotIn("continue-on-error", step)
        self.assertEqual(set(jobs["go-test"]["strategy"]["matrix"]), {"leg"})
        run_leg, = (s for s in jobs["go-test"]["steps"] if "scripts/ci-test-leg" in s.get("run", ""))
        self.assertEqual(set(run_leg), {"name", "run"})
        self.assertEqual(run_leg["run"], 'scripts/ci-test-leg "${{ matrix.leg }}" coverage-profiles')
        proof, = (s for s in jobs["go-coverage"]["steps"] if s.get("run") == "scripts/ci-test-leg --check-partition")
        self.assertEqual(set(proof), {"name", "run"})

        verify, = rollup["steps"]
        self.assertEqual(set(verify), {"name", "run"})

        def ci_pass(*results):
            script = verify["run"]
            for bad in ("failure", "cancelled"):
                expr = "${{ contains(needs.*.result, '%s') }}" % bad
                self.assertEqual(script.count(expr), 1, expr)
                script = script.replace(expr, str(bad in results).lower())
            return subprocess.run(["bash", "-e", "-c", script], capture_output=True).returncode

        self.assertEqual(ci_pass("success", "skipped"), 0)
        self.assertEqual(ci_pass("success", "failure"), 1)
        self.assertEqual(ci_pass("success", "cancelled"), 1)

        delivered, = (s for s in jobs["go-coverage"]["steps"] if s.get("name") == "Every leg delivered profiles")
        self.assertEqual(set(delivered), {"name", "run"})
        legs = subprocess.check_output([str(ROOT / "scripts/ci-test-leg"), "--list"], text=True).split()
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            (root / "scripts").mkdir()
            for name in ("ci-test-leg", "test"):
                shutil.copy(ROOT / "scripts" / name, root / "scripts" / name)
            (root / "go.work").write_text("go 1.21\n")
            for leg in legs:
                (root / "coverage-profiles" / f"go-coverage-{leg}").mkdir(parents=True)
                (root / "coverage-profiles" / f"go-coverage-{leg}" / f"{leg}-1.out").write_text("mode: atomic\n")

            def check():
                return subprocess.run(["bash", "-e", "-c", delivered["run"]], cwd=root,
                                      capture_output=True, text=True)

            result = check()
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            for leg in legs:
                with self.subTest(missing=leg):
                    # A leg that never ran has no artifact, so no directory either.
                    artifact = root / "coverage-profiles" / f"go-coverage-{leg}"
                    artifact.rename(root / "away")
                    result = check()
                    self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                    self.assertIn(f"No coverage profiles from leg {leg} ", result.stdout)
                    (root / "away").rename(artifact)

    def test_a_leg_runs_its_filter_and_fails_with_any_part(self):
        # Stub go: it logs each `go test` and fails the one naming FAKE_GO_FAIL.
        # Stub docker: not there.
        stubs = {
            "docker": "exit 1",
            "go": 'if [ "$1" = list ]; then echo "$PWD/x"; exit 0; fi\n'
                  'for a; do printf "<%s>" "$a"; done >> "$FAKE_GO_LOG"; echo >> "$FAKE_GO_LOG"\n'
                  'case "$*" in *"$FAKE_GO_FAIL"*) exit 1 ;; esac',
        }
        # A gate container sets FISHHAWK_TEST_P; the command below has the defaults.
        env = {k: v for k, v in os.environ.items() if not k.startswith("FISHHAWK_")}
        shim = "./cmd/fishhawk-mcp-shim"  # the first of backend-rest's two parts
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            for name in ("scripts", "backend/x", "bin"):
                (root / name).mkdir(parents=True)
            for name in ("ci-test-leg", "test"):
                shutil.copy(ROOT / "scripts" / name, root / "scripts" / name)
            (root / "go.work").write_text("go 1.21\n")
            for name, body in stubs.items():
                (root / "bin" / name).write_text(f"#!/bin/sh\n{body}\n")
                (root / "bin" / name).chmod(0o755)

            def run_leg(leg, fail="no such part"):
                log = root / "go.log"
                log.write_text("")
                result = subprocess.run(
                    ["bash", str(root / "scripts/ci-test-leg"), leg, str(root / "out")],
                    env={**env, "PATH": f"{root / 'bin'}:{os.environ['PATH']}",
                         "TMPDIR": td, "FISHHAWK_TEST_LEASE_DIR": str(root / "leases"),
                         "FAKE_GO_LOG": str(log), "FAKE_GO_FAIL": fail},
                    capture_output=True, text=True)
                return result.returncode, log.read_text().splitlines()

            for part in "abcd":
                leg = f"backend-server-{part}"
                with self.subTest(leg):
                    plan = subprocess.check_output(
                        [str(ROOT / "scripts/ci-test-leg"), "--plan", leg], text=True).strip()
                    _, args, package = plan.split("|")
                    code, calls = run_leg(leg)
                    self.assertEqual((code, len(calls)), (0, 1))
                    flag, pattern = args.split(" ")
                    # The whole command, so that no other flag can narrow the leg.
                    profile = (root / "out").resolve() / f"{leg}-1.out"
                    want = ["test", "-race", "-p", "4", "-timeout", "20m", "-covermode=atomic",
                            f"-coverprofile={profile}", flag, pattern, package]
                    self.assertEqual(calls[0], "".join(f"<{a}>" for a in want))
                    self.assertEqual(run_leg(leg, fail=package)[0], 1)
            with self.subTest("the first of two parts fails"):
                code, calls = run_leg("backend-rest")
                self.assertEqual((code, len(calls)), (0, 2))
                self.assertIn(shim, calls[0])
                code, calls = run_leg("backend-rest", fail=shim)
                self.assertEqual((code, len(calls)), (1, 2))

    def test_pull_requests_gate_patch_coverage_against_their_base(self):
        # #5827: the coverage job applies scripts/test verify's patch gate.
        job = CI["jobs"]["go-coverage"]
        self.assertIn("go-coverage", CI["jobs"]["ci-pass"]["needs"])
        checkout = job["steps"][0]
        self.assertTrue(checkout["uses"].startswith("actions/checkout@"))
        # The base and its merge base must be in the clone; no token persisted.
        self.assertEqual(checkout["with"]["fetch-depth"], "0")
        self.assertEqual(checkout["with"]["persist-credentials"], "false")
        gates = [s for s in job["steps"] if "--patch-coverage" in s.get("run", "")]
        self.assertEqual(len(gates), 1)
        gate = gates[0]
        self.assertEqual(gate["if"], "${{ github.event_name == 'pull_request' }}")
        self.assertNotIn("continue-on-error", gate)
        # The base arrives through env, never interpolated into the script.
        self.assertEqual(gate["env"]["BASE_SHA"], "${{ github.event.pull_request.base.sha }}")
        self.assertNotIn("${{", gate["run"])
        self.assertEqual(
            gate["run"],
            'scripts/ci-test-leg --patch-coverage "$BASE_SHA" coverage-profiles/*/*.out',
        )
        # It gates the profiles only after every leg is proven to have delivered.
        names = [s.get("name", "") for s in job["steps"]]
        self.assertLess(names.index("Every leg delivered profiles"), names.index(gate["name"]))

    def test_install_zsh_is_resilient_to_mirror_dns(self):
        # #5177: a transient azure.archive.ubuntu.com DNS failure must not fail
        # the required Repository validation or backend-rest legs.
        install_zsh, = (s["run"] for s in CI["jobs"]["repository-checks"]["steps"]
                        if "command -v zsh" in s.get("run", ""))
        self.assertIn("zsh=5.9-6ubuntu2", install_zsh)
        self.assertIn("archive.ubuntu.com", install_zsh)

        def run_script(preinstalled: bool, fail_until_fallback: bool, always_fail: bool):
            with tempfile.TemporaryDirectory() as td:
                td_path = Path(td)
                fake_bin = td_path / "bin"
                fake_bin.mkdir()
                for tool in ("sed", "cp", "rm", "mktemp", "sleep", "cat", "grep", "chmod"):
                    resolved = shutil.which(tool)
                    if resolved:
                        (fake_bin / tool).symlink_to(resolved)
                sources = td_path / "ubuntu.sources"
                sources.write_text("URIs: http://azure.archive.ubuntu.com/ubuntu/\n")
                sudo_log = td_path / "sudo.log"
                if preinstalled:
                    zsh_stub = fake_bin / "zsh"
                    zsh_stub.write_text("#!/bin/sh\nexit 0\n")
                    zsh_stub.chmod(0o755)
                sudo_stub = fake_bin / "sudo"
                sudo_stub.write_text(
                    "#!/bin/sh\n"
                    f'printf "%s\\n" "$*" >> "{sudo_log}"\n'
                    'case "$1" in\n'
                    "  apt-get)\n"
                    f'    if [ "{int(always_fail)}" = "1" ]; then exit 100; fi\n'
                    f'    if [ "{int(fail_until_fallback)}" = "1" ] && grep -q "azure\\.archive\\.ubuntu\\.com" "{sources}"; then\n'
                    "      echo \"Temporary failure resolving 'azure.archive.ubuntu.com'\" >&2\n"
                    "      exit 100\n"
                    "    fi\n"
                    '    if [ "$2" = "install" ]; then\n'
                    f'      printf "#!/bin/sh\\nexit 0\\n" > "{fake_bin}/zsh"\n'
                    f'      chmod +x "{fake_bin}/zsh"\n'
                    "    fi\n"
                    "    exit 0\n"
                    "    ;;\n"
                    '  *) exec "$@" ;;\n'
                    "esac\n"
                )
                sudo_stub.chmod(0o755)
                env = {
                    "PATH": str(fake_bin),
                    "APT_SOURCES_FILE": str(sources),
                    "APT_SLEEP_STEP": "0",
                    "TMPDIR": str(td_path),
                }
                res = subprocess.run(
                    [shutil.which("bash") or "/bin/bash", "-euo", "pipefail", "-c", install_zsh],
                    env=env, capture_output=True, text=True,
                )
                log_text = sudo_log.read_text() if sudo_log.exists() else ""
                return res, log_text, sources.read_text()

        with self.subTest("preinstalled zsh skips apt-get"):
            res, log_text, _ = run_script(preinstalled=True, fail_until_fallback=False, always_fail=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(log_text, "")
            self.assertIn("/bin/zsh", res.stdout)

        with self.subTest("azure mirror DNS failure falls back to archive.ubuntu.com"):
            res, log_text, sources_after = run_script(preinstalled=False, fail_until_fallback=True, always_fail=False)
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertNotIn("azure.archive.ubuntu.com", sources_after)
            self.assertIn("archive.ubuntu.com", sources_after)
            self.assertIn("apt-get install", log_text)
            self.assertIn("/bin/zsh", res.stdout)

        with self.subTest("persistent apt failure fails closed"):
            res, _, _ = run_script(preinstalled=False, fail_until_fallback=False, always_fail=True)
            self.assertNotEqual(res.returncode, 0)

    GOLANGCI_WORKFLOWS = ("ci", "backend-release", "cli-release", "mcp-release", "runner-release")
    INSTALLER_URL = re.compile(r"https://raw\.githubusercontent\.com/golangci/golangci-lint/v\d+\.\d+\.\d+/install\.sh")
    SHELL_OF_DOWNLOAD = re.compile(
        r"(?:^|[\s/])(?:ba|da|z)?sh\s[^\n]*(?:<\(|\$\(|`)\s*(?:curl|wget)\b", re.M)

    def piped_downloads(self, script):
        """Commands that feed a curl or wget download straight into a shell or tar.

        A lint for the usual forms, not a shell parser: it splits on operators
        without reading quotes.
        """
        code = re.sub(r"\\\n\s*", " ", script)
        code = re.sub(r"(?m)(?:^|\s)#.*$", "", code)
        code = re.sub(r"\|\s*\n\s*", "| ", code)
        found = self.SHELL_OF_DOWNLOAD.findall(code)
        for pipeline in re.split(r"&&|\|\||;|\n", code):
            downloading = False
            for command in re.split(r"\|&?", pipeline):
                names = {word.rsplit("/", 1)[-1] for word in re.split(r"[\s(){}]+", command)}
                if downloading and names & {"sh", "bash", "dash", "zsh", "tar"}:
                    found.append(pipeline.strip())
                    break
                downloading = downloading or bool(names & {"curl", "wget"})
        return found

    def test_no_download_is_piped_into_a_shell(self):
        # #6506: `bash -e` without pipefail reports only the last command of a
        # pipeline, so `curl | sh` passes when the download fails. Download to
        # a file and run the file instead.
        for bad in (
            "curl -f https://x.test/i.sh | sh",
            "curl -f https://x.test/i.sh \\\n  | sh -s -- v1",
            "curl -f https://x.test/i.sh |\n  sudo -E bash",
            "wget -qO- https://x.test/a.tgz | tar xz",
            "curl -f https://x.test/i.sh |& sh",
            "curl -f https://x.test/i.sh | tee log | /bin/sh",
            "curl -f https://x.test/i.sh | env CI=1 sh",
            "curl -f https://x.test/i.sh | sudo -u runner bash",
            "curl -f https://x.test/a.tgz | (tar xz)",
            "bash <(curl -f https://x.test/i.sh)",
            'sh -c "$(curl -f https://x.test/i.sh)"',
        ):
            self.assertTrue(self.piped_downloads(bad), bad)
        for good in (
            "curl -o f https://x.test/i.sh\nsh f",
            "curl -f x || sh fallback",
            "# curl x | sh",
            "curl -o f x # never curl x | sh",
            "curl x | jq .",
            "curl -o f x && git archive HEAD | tar -x",
            'scripts/check.sh "$(curl -f x)"',
        ):
            self.assertFalse(self.piped_downloads(good), good)

        def run_scripts(node):
            if isinstance(node, dict):
                for key, value in node.items():
                    if key == "run" and isinstance(value, str):
                        yield value
                    else:
                        yield from run_scripts(value)
            elif isinstance(node, list):
                for value in node:
                    yield from run_scripts(value)

        paths = [p for ext in ("yml", "yaml") for p in (ROOT / ".github").rglob(f"*.{ext}")]
        self.assertGreater(len(paths), len(self.GOLANGCI_WORKFLOWS))
        for path in paths:
            for script in run_scripts(yaml.load(path.read_text(), Loader=yaml.BaseLoader)):
                with self.subTest(path=str(path.relative_to(ROOT))):
                    self.assertFalse(self.piped_downloads(script), script)

    def test_golangci_install_fails_on_a_failed_download(self):
        # #6506: runs the real step script against a local server, under the
        # shell GitHub uses for a step with no `shell:` key.
        scripts = {}
        for name in self.GOLANGCI_WORKFLOWS:
            steps = [s for job in workflow(f"{name}.yml")["jobs"].values()
                     for s in job.get("steps", []) if self.INSTALLER_URL.search(s.get("run", ""))]
            self.assertEqual(len(steps), 1, name)
            self.assertNotIn("shell", steps[0], name)
            self.assertNotIn("continue-on-error", steps[0], name)
            scripts[name] = "\n".join(
                l for l in steps[0]["run"].splitlines() if not l.lstrip().startswith("#"))
        self.assertEqual(len(set(scripts.values())), 1, "the five install steps must stay identical")
        script = scripts["ci"]
        retries, = re.findall(r"--retry (\d+)\b", script)
        self.assertIn(int(retries), range(1, 11))

        def run_step(statuses, retry, headers=()):
            """Serve one status per request (the last repeats); return the result and request count."""
            requests = []

            class Handler(http.server.BaseHTTPRequestHandler):
                def do_GET(self):
                    status = statuses[min(len(requests), len(statuses) - 1)]
                    requests.append(self.path)
                    body = b'echo "installed $*"\n' if status == 200 else b"echo ran-error-body\n"
                    self.send_response(status)
                    self.send_header("Content-Length", str(len(body)))
                    for header in headers:
                        self.send_header(*header)
                    self.end_headers()
                    self.wfile.write(body)

                def log_message(self, *args):
                    pass

            server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                with tempfile.TemporaryDirectory() as td:
                    go = Path(td) / "go"
                    go.write_text("#!/bin/sh\necho /gopath\n")
                    go.chmod(0o755)
                    local = self.INSTALLER_URL.sub(
                        f"http://127.0.0.1:{server.server_port}/install.sh", script)
                    # Fewer retries only shorten curl's backoff in this test.
                    local = local.replace(f"--retry {retries}", f"--retry {retry}")
                    env = {**os.environ, "PATH": f"{td}:{os.environ['PATH']}", "RUNNER_TEMP": td,
                           "NO_PROXY": "127.0.0.1", "no_proxy": "127.0.0.1"}
                    result = subprocess.run(["bash", "-e", "-c", local], env=env,
                                            capture_output=True, text=True, timeout=60)
                    return result, len(requests)
            finally:
                server.shutdown()
                server.server_close()

        with self.subTest("success passes the pinned version to the installer"):
            result, count = run_step([200], 1)
            self.assertEqual((result.returncode, count), (0, 1), result.stderr)
            self.assertRegex(result.stdout, r"^installed -b /gopath/bin v\d+\.\d+\.\d+\n$")

        with self.subTest("one 503 is retried"):
            result, count = run_step([503, 200], 1)
            self.assertEqual((result.returncode, count), (0, 2), result.stderr)
            self.assertIn("installed", result.stdout)

        with self.subTest("a persistent 503 fails with curl's exit code and error"):
            result, count = run_step([503], 1)
            self.assertEqual((result.returncode, count), (22, 2), result.stderr)
            self.assertEqual(result.stdout, "")
            self.assertRegex(result.stderr.strip().splitlines()[-1], r"^curl: \(22\).*503")

        with self.subTest("a long Retry-After cannot hold the step"):
            result, count = run_step([503], 1, [("Retry-After", "3600")])
            self.assertEqual((result.returncode, count), (22, 1), result.stderr)
            self.assertIn("503", result.stderr)

    # ADR-157 (#5826): the leaf jobs a forge-check declaration may credit. A
    # declaration names them by check-run name, so a rename here strands it.
    CREDITED_LEAF_JOBS = {
        "repository-checks": "Repository validation",
        "go-test": "Go (test ${{ matrix.leg }})",
        "go-coverage": "Go (coverage gate)",
        "ts": "TypeScript (lint + build + test)",
    }
    HEAD_REF = "${{ github.event.pull_request.head.sha }}"

    def test_credited_leaf_jobs_check_out_the_pull_request_head(self):
        jobs = CI["jobs"]
        for job_id, name in self.CREDITED_LEAF_JOBS.items():
            with self.subTest(job=job_id):
                self.assertEqual(jobs[job_id]["name"], name,
                                 "a credited leaf job was renamed: update the ADR-157 declaration with it")
                self.assertIn(job_id, jobs["ci-pass"]["needs"])
                checkouts = [s for s in jobs[job_id]["steps"]
                             if s.get("uses", "").startswith("actions/checkout@")]
                self.assertEqual(len(checkouts), 1)
                self.assertEqual(checkouts[0].get("with", {}).get("ref"), self.HEAD_REF,
                                 "ADR-157 head_checkout: a credited job must test the PR head SHA")
        # Every other job keeps the default checkout (the merge ref on PRs).
        for job_id, job in jobs.items():
            if job_id in self.CREDITED_LEAF_JOBS:
                continue
            for step in job.get("steps", []):
                if step.get("uses", "").startswith("actions/checkout@"):
                    self.assertNotIn("ref", step.get("with", {}), job_id)

    def test_no_pull_request_job_can_write_check_runs(self):
        # ADR-157 D3 attestation: no job that runs PR-controlled code holds a
        # credential that can create or update a check run. GitHub Actions'
        # token can only do so with checks: or statuses: write.
        self.assertEqual(CI["permissions"], {"contents": "read"})
        pr_workflows = set()
        for path in sorted((ROOT / ".github/workflows").glob("*.yml")):
            data = workflow(path.name)
            on = data.get("on", {})
            events = {on} if isinstance(on, str) else set(on)
            self.assertNotIn("pull_request_target", events, path.name)
            if "pull_request" in events:
                pr_workflows.add(path.name)
            for scope in [data, *data.get("jobs", {}).values()]:
                perms = scope.get("permissions", {})
                self.assertNotIn(perms, ("write-all",), path.name)
                if isinstance(perms, dict):
                    for scope_name in ("checks", "statuses"):
                        self.assertNotEqual(perms.get(scope_name), "write", f"{path.name}: {scope_name}")
        self.assertEqual(
            pr_workflows, {"ci.yml"},
            "A new pull_request-triggered workflow changes ADR-157's attestations. "
            "If a forge-check declaration should credit its jobs, check out "
            "github.event.pull_request.head.sha, add them to CREDITED_LEAF_JOBS and "
            "to the declaration (Captain adoption, tier I). Otherwise list the "
            "workflow here as uncredited and in the declaration's jobs outside the "
            "verify command. Either way it must not grant checks: or statuses: write.",
        )

    def test_queue_configuration_and_job_timeouts(self):
        for path in (ROOT / ".github/workflows").glob("*.yml"):
            self.assertNotIn("ubuntu-latest", path.read_text(), path.name)
            data = workflow(path.name)
            scopes = [data, *data.get("jobs", {}).values()]
            for scope in scopes:
                concurrency = scope.get("concurrency", {})
                if isinstance(concurrency, dict) and "queue" in concurrency:
                    self.assertIn(concurrency["queue"], ["max", "single"])
                    if concurrency["queue"] == "max":
                        self.assertEqual(concurrency["cancel-in-progress"], "false")
                if "runs-on" in scope:
                    self.assertGreater(int(scope["timeout-minutes"]), 0, path.name)
                    self.assertLessEqual(int(scope["timeout-minutes"]), 120, path.name)
        self.assertEqual(workflow("fishhawk.yml")["concurrency"]["queue"], "max")

    def test_gate_publisher_reuses_tested_archives(self):
        build = workflow("gate-image.yml")["jobs"]["build"]
        self.assertNotIn("permissions", build)
        commands = "\n".join(step.get("run", "") for step in build["steps"])
        self.assertIn('docker load --input "$RUNNER_TEMP/gate-$ARCH.tar"', commands)
        self.assertIn("scripts/check-gate-image --image fishhawk-gate:ci-", commands)
        image_build = next(s for s in build["steps"] if "build-push-action" in s.get("uses", ""))
        self.assertEqual(image_build["with"]["build-contexts"], "frontend=./frontend")
        offline = next(s for s in build["steps"] if s.get("name") == "Offline frontend gate")
        self.assertIn("--network=none", offline["run"])
        self.assertIn("fishhawk-gate:ci-${{ matrix.arch }} scripts/check-frontend", offline["run"])
        archive = next(s for s in build["steps"] if "upload-artifact" in s.get("uses", ""))
        self.assertLess(build["steps"].index(offline), build["steps"].index(archive))
        publisher = workflow("gate-image-publish.yml")
        self.assertEqual(set(publisher["on"]), {"workflow_call"})
        steps = publisher["jobs"]["publish"]["steps"]
        self.assertFalse(any("build-push-action" in step.get("uses", "") for step in steps))
        downloaded = {s["with"]["name"] for s in steps if "download-artifact" in s.get("uses", "")}
        self.assertEqual(downloaded, {"gate-image-amd64", "gate-image-arm64"})

    def test_mutable_image_tags_are_serialized_and_freshness_checked(self):
        for file, job in [("backend-build.yml", "build-and-push"), ("gate-image-publish.yml", "publish")]:
            data = workflow(file)
            self.assertEqual(set(data["on"]), {"workflow_call"})
            publish = data["jobs"][job]
            self.assertEqual(publish["concurrency"]["cancel-in-progress"], "false")
            self.assertEqual(publish["concurrency"]["queue"], "max")
            promote = publish["steps"][-1]["run"]
            self.assertIn('scripts/ci-image-current', promote)
            self.assertIn('git fetch --no-tags origin main', promote)
            self.assertIn('*) exit "$rc"', promote)
            self.assertIn("imagetools create", promote)
        backend = workflow("backend-build.yml")["jobs"]["build-and-push"]
        build = next(s for s in backend["steps"] if s.get("id") == "build")
        self.assertIn("GIT_SHA=${{ github.sha }}", build["with"]["build-args"])

    def test_release_test_jobs_cannot_sign_or_publish(self):
        for component in ["cli", "runner", "mcp", "backend"]:
            data = workflow(f"{component}-release.yml")
            self.assertEqual(data["permissions"], {"contents": "read"})
            for name, job in data["jobs"].items():
                if name != "release":
                    self.assertNotIn("permissions", job)
                    self.assertFalse(any("cosign" in step.get("run", "") for step in job["steps"]))
            release = data["jobs"]["release"]
            self.assertTrue(release["needs"])
            self.assertEqual(release["permissions"]["id-token"], "write")
            for step in release["steps"]:
                self.assertNotIn("go test", step.get("run", ""))
                if "action-gh-release" in step.get("uses", ""):
                    self.assertEqual(step["with"]["fail_on_unmatched_files"], "true")

    def test_aws_credentials_depend_on_protection_and_validation_jobs(self):
        jobs = workflow("infra-apply.yml")["jobs"]
        self.assertEqual(set(jobs["apply"]["needs"]), {"protections", "validate"})
        self.assertNotIn("id-token", jobs["protections"]["permissions"])
        self.assertIn("scripts/check-deploy-environment.py", jobs["protections"]["steps"][-1]["run"])

    def test_runner_action_pins_antigravity_cli_and_gates_credentials(self):
        action = yaml.load((ROOT / "runner/action.yml").read_text(), Loader=yaml.BaseLoader)
        inputs = action["inputs"]
        self.assertIn("antigravity", inputs["agent"]["description"])
        self.assertIn("gemini-api-key", inputs)

        steps = action["runs"]["steps"]
        install = next((s for s in steps if s.get("name") == "Install Antigravity CLI"), None)
        self.assertIsNotNone(install, "runner/action.yml must define Install Antigravity CLI step")
        self.assertEqual(install["if"], "${{ inputs.agent == 'antigravity' }}")
        run_script = install["run"]
        self.assertIn('AGY_VERSION="1.5.25"', run_script)
        self.assertIn("sha512=", run_script)
        self.assertIn("GITHUB_PATH", run_script)
        self.assertNotIn("install.sh", run_script, "must pin immutable release archives, not floating install.sh")

        runner_step = next(s for s in steps if s.get("name") == "Run fishhawk-runner")
        env = runner_step["env"]
        self.assertEqual(env["ANTHROPIC_API_KEY"], "${{ inputs.agent == 'claude-code' && inputs.anthropic-api-key || '' }}")
        self.assertEqual(env["OPENAI_API_KEY"], "${{ inputs.agent == 'codex' && inputs.openai-api-key || '' }}")
        self.assertEqual(env["GEMINI_API_KEY"], "${{ inputs.agent == 'antigravity' && inputs.gemini-api-key || '' }}")


class ImageFreshness(unittest.TestCase):
    def test_frontend_gate_inputs_prevent_stale_promotion(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            def git(*args):
                return subprocess.check_output(["git", "-c", "user.name=CI test", "-c",
                    "user.email=ci@example.invalid", "-c", "commit.gpgsign=false", *args], cwd=root, text=True).strip()
            git("init", "--quiet")
            git("commit", "--quiet", "--allow-empty", "-m", "base")
            for path in ["frontend/package.json", "frontend/pnpm-lock.yaml",
                         "scripts/check-frontend", "scripts/verify-change"]:
                with self.subTest(path=path):
                    base = git("rev-parse", "HEAD")
                    file = root / path
                    file.parent.mkdir(parents=True, exist_ok=True)
                    file.write_text("changed input")
                    git("add", ".")
                    git("commit", "--quiet", "-m", "change input")
                    result = subprocess.run([str(ROOT / "scripts/ci-image-current"), "gate", base, "HEAD"],
                        cwd=root, capture_output=True, text=True)
                    self.assertEqual(result.returncode, 1, result.stderr)

    def test_unrelated_commits_can_promote_but_changed_inputs_and_unknown_refs_cannot(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            def git(*args):
                return subprocess.check_output(["git", "-c", "user.name=CI test", "-c",
                    "user.email=ci@example.invalid", "-c", "commit.gpgsign=false", *args], cwd=root, text=True).strip()
            git("init", "--quiet")
            (root / "pricing").mkdir()
            (root / "pricing/pricing.go").write_text("original")
            (root / "README.md").write_text("original")
            git("add", ".")
            git("commit", "--quiet", "-m", "base")
            base = git("rev-parse", "HEAD")
            (root / "README.md").write_text("documentation only")
            git("commit", "--quiet", "-am", "docs")
            def check(kind, revision="HEAD"):
                return subprocess.run([str(ROOT / "scripts/ci-image-current"), kind, base, revision],
                    cwd=root, capture_output=True, text=True).returncode
            self.assertEqual(check("backend"), 0)
            self.assertEqual(check("gate"), 0)
            (root / "pricing/pricing.go").write_text("changed pricing")
            git("commit", "--quiet", "-am", "code")
            self.assertEqual(check("backend"), 1)
            self.assertEqual(check("gate"), 0)
            (root / "deploy/gate-image").mkdir(parents=True)
            (root / "deploy/gate-image/Dockerfile").write_text("changed image")
            git("add", ".")
            git("commit", "--quiet", "-m", "image")
            self.assertEqual(check("gate"), 1)
            self.assertEqual(check("backend", "missing-ref"), 2)
            self.assertEqual(check("gate", "--help"), 2)


class DeploymentProtections(unittest.TestCase):
    def setUp(self):
        self.env = {"name": "prod", "can_admins_bypass": False,
                    "deployment_branch_policy": {"custom_branch_policies": True, "protected_branches": False},
                    "protection_rules": [{"type": "required_reviewers", "prevent_self_review": True,
                                          "reviewers": [{"type": "Team", "reviewer": {"id": 1}}]}]}
        self.pages = [{"branch_policies": [{"name": "main", "type": "branch"}]}]

    def test_protected_prod_and_main_only_dev_pass(self):
        GUARD.validate("prod", self.env, self.pages)
        dev = copy.deepcopy(self.env)
        dev.update(name="dev", protection_rules=[])
        GUARD.validate("dev", dev, self.pages)

    def test_missing_or_weakened_prod_protections_fail(self):
        for change in [dict(protection_rules=[]), dict(deployment_branch_policy=None),
                       dict(name="dev"),
                       dict(protection_rules=[{"type": "required_reviewers", "reviewers": []}])]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                GUARD.validate("prod", {**self.env, **change}, self.pages)
        self.env["protection_rules"][0]["prevent_self_review"] = False
        with self.assertRaises(ValueError):
            GUARD.validate("prod", self.env, self.pages)

    def test_additional_policy_on_later_page_is_rejected(self):
        pages = self.pages + [{"branch_policies": [{"name": "*", "type": "branch"}]}]
        with self.assertRaises(ValueError):
            GUARD.validate("prod", self.env, pages)
        with self.assertRaises(ValueError):
            GUARD.validate("prod", self.env, [{"branch_policies": [{"name": "main", "type": "tag"}]}])


if __name__ == "__main__":
    unittest.main()

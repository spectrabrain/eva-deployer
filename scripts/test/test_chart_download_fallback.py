#!/usr/bin/env python3
"""Exercise chart acquisition against local HTTP endpoints without a cluster."""

import hashlib
import io
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import patch
from urllib.request import urlopen

import yaml


ROOT = Path(__file__).resolve().parents[2]


def setUpModule():
    if os.environ.get("EVA_TEST_HELM_DOWNLOAD") != "1":
        return
    temporary = tempfile.TemporaryDirectory(prefix="eva-chart-fallback-helm-")
    unittest.addModuleCleanup(temporary.cleanup)
    source = (ROOT / "tools/eva/internal/runtime/bootstrap_online.go").read_text()
    artifact = re.search(r'Name:\s*"helm",\s*URL:\s*"([^"]+)",\s*SHA256:\s*"([0-9a-f]{64})"', source)
    if artifact is None:
        raise AssertionError("Managed Helm runtime artifact must have a checksum pin")
    url, checksum = artifact.groups()
    with urlopen(url, timeout=120) as response:
        data = response.read()
    if hashlib.sha256(data).hexdigest() != checksum:
        raise AssertionError("Managed Helm archive checksum mismatch")
    with tarfile.open(fileobj=io.BytesIO(data)) as archive:
        member = archive.getmember("linux-amd64/helm")
        if not member.isfile():
            raise AssertionError("Managed Helm binary must be a regular file")
        with archive.extractfile(member) as stream:
            binary = Path(temporary.name) / "helm"
            binary.write_bytes(stream.read())
    binary.chmod(0o700)
    environment = patch.dict(os.environ, PATH=temporary.name + os.pathsep + os.environ.get("PATH", ""))
    environment.start()
    unittest.addModuleCleanup(environment.stop)


def chart_archive(version="3.4.0"):
    output = io.BytesIO()
    metadata = f"apiVersion: v2\nname: eva-test\nversion: {version}\n".encode()
    with tarfile.open(fileobj=output, mode="w:gz") as archive:
        member = tarfile.TarInfo("eva-test/Chart.yaml")
        member.size = len(metadata)
        archive.addfile(member, io.BytesIO(metadata))
    return output.getvalue()


class Handler(BaseHTTPRequestHandler):
    routes = {}
    requests = []

    def log_message(self, *args):
        pass

    def do_GET(self):
        self.requests.append(self.path)
        status, body, delay = self.routes[self.path]
        time.sleep(delay)
        try:
            self.send_response(status)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass  # Expected when the primary endpoint exceeds the timeout.


class ChartDownloadFallbackTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.ansible = shutil.which("ansible-playbook")
        if not cls.ansible or not shutil.which("helm"):
            raise RuntimeError("ansible-playbook and helm are required")
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        cls.server.daemon_threads = True
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()
        cls.base = f"http://127.0.0.1:{cls.server.server_port}"

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="eva-chart-fallback-test-")
        self.addCleanup(self.temporary.cleanup)
        self.work = Path(self.temporary.name)
        Handler.requests.clear()
        Handler.routes = {
            "/primary": (200, chart_archive(), 0),
            "/raw": (200, chart_archive(), 0),
            "/repo/eva-test-3.4.0.tgz": (200, chart_archive(), 0),
        }
        index = {"apiVersion": "v1", "entries": {"eva-test": [{
            "apiVersion": "v2", "name": "eva-test", "version": "3.4.0",
            "urls": [self.base + "/repo/eva-test-3.4.0.tgz"],
            "digest": hashlib.sha256(Handler.routes["/repo/eva-test-3.4.0.tgz"][1]).hexdigest()}]}}
        Handler.routes["/repo/index.yaml"] = (200, yaml.safe_dump(index).encode(), 0)
        self.env = os.environ.copy()
        self.env.update(ANSIBLE_ROLES_PATH=str(ROOT / "src/solution/roles"),
                        ANSIBLE_LOCAL_TEMP=str(self.work / "ansible-tmp"),
                        ANSIBLE_NOCOLOR="1", NO_PROXY="127.0.0.1", no_proxy="127.0.0.1")

    def run_role(self, *, deploy_failure=False, check=False, fresh_directory=False,
                 repository=False, preceding_repository=False):
        tasks = [{"ansible.builtin.include_role": {"name": "eva_chart_download"}}]
        if preceding_repository:
            tasks.insert(0, {"ansible.builtin.include_role": {"name": "eva_chart_download"}, "vars": {
                "eva_chart_download_primary_repo": self.base + "/repo",
                "eva_chart_download_dest": str(self.work / "previous.tgz")}})
        if deploy_failure:
            tasks.append({"ansible.builtin.fail": {"msg": "fixture deployment failed"}})
        playbook = [{"hosts": "localhost", "connection": "local", "gather_facts": False,
                     "vars": {"ansible_python_interpreter": shutil.which("python3"),
                              "eva_chart_download_name": "eva-test", "eva_chart_download_version": "3.4.0",
                              "eva_chart_download_primary_url": self.base + "/primary",
                              "eva_chart_download_fallback_url": self.base + "/raw",
                              "eva_chart_download_dest": str(self.work / "new-directory/chart.tgz" if fresh_directory
                                                             else self.work / "chart.tgz"),
                              "eva_chart_download_timeout": 1}, "tasks": tasks}]
        if repository:
            playbook[0]["vars"]["eva_chart_download_primary_repo"] = self.base + "/repo"
        path = self.work / "playbook.yaml"
        path.write_text(yaml.safe_dump(playbook))
        return subprocess.run([self.ansible, "-i", "localhost,", str(path)] + (["--check"] if check else []),
                              env=self.env, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=40)

    def test_primary_success_does_not_contact_raw(self):
        result = self.run_role()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(Handler.requests, ["/primary"])

    def test_download_errors_fall_back_to_same_version(self):
        for status in (403, 404, 503):
            with self.subTest(status=status):
                Handler.requests.clear()
                Handler.routes["/primary"] = (status, b"unavailable", 0)
                result = self.run_role()
                self.assertEqual(result.returncode, 0, result.stdout)
                self.assertEqual(Handler.requests, ["/primary", "/raw"])
                self.assertEqual((self.work / "chart.tgz").read_bytes(), Handler.routes["/raw"][1])

    def test_primary_timeout_uses_raw(self):
        Handler.routes["/primary"] = (200, chart_archive(), 3)
        result = self.run_role()
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(Handler.requests, ["/primary", "/raw"])

    def test_repository_primary_and_download_failures(self):
        for failure in (None, "/repo/index.yaml", "/repo/eva-test-3.4.0.tgz"):
            with self.subTest(failure=failure):
                Handler.requests.clear()
                original = Handler.routes.get(failure)
                if failure:
                    Handler.routes[failure] = (503, b"unavailable", 0)
                result = self.run_role(repository=True)
                self.assertEqual(result.returncode, 0, result.stdout)
                self.assertEqual(Handler.requests[0], "/repo/index.yaml")
                self.assertEqual(Handler.requests.count("/raw"), int(failure is not None))
                if failure:
                    Handler.routes[failure] = original

    def test_repository_result_does_not_leak_into_later_direct_fallback(self):
        Handler.routes["/primary"] = (503, b"unavailable", 0)
        result = self.run_role(preceding_repository=True)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(Handler.requests, ["/repo/index.yaml", "/repo/eva-test-3.4.0.tgz", "/primary", "/raw"])

    def test_both_fail_without_installing_an_existing_file(self):
        Handler.routes["/primary"] = (503, b"unavailable", 0)
        Handler.routes["/raw"] = (404, b"missing", 0)
        (self.work / "chart.tgz").write_bytes(b"old chart")
        result = self.run_role()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(Handler.requests, ["/primary", "/raw"])
        self.assertEqual((self.work / "chart.tgz").read_bytes(), b"old chart")

    def test_wrong_version_is_rejected_without_trying_another_source(self):
        Handler.routes["/primary"] = (200, chart_archive("3.3.0"), 0)
        result = self.run_role()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Refusing to deploy a different chart or version", result.stdout)
        self.assertEqual(Handler.requests, ["/primary"])

    def test_wrong_fallback_version_is_rejected(self):
        Handler.routes["/primary"] = (503, b"unavailable", 0)
        Handler.routes["/raw"] = (200, chart_archive("3.3.0"), 0)
        result = self.run_role()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Refusing to deploy a different chart or version", result.stdout)

    def test_deployment_error_does_not_trigger_a_download_retry(self):
        result = self.run_role(deploy_failure=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("fixture deployment failed", result.stdout)
        self.assertEqual(Handler.requests, ["/primary"])

    def test_dry_run_can_inspect_a_downloaded_chart(self):
        result = self.run_role(check=True, fresh_directory=True)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertTrue((self.work / "new-directory/chart.tgz").exists())

    def test_preparation_helper_preserves_order_and_atomic_downloads(self):
        # Run from the files that actually ship with the preparation backend.
        # A source-only test would miss a helper omitted from build_release.sh.
        build_source = (ROOT / "scripts/release/build_release.sh").read_text()
        manifest = re.search(r"remote_backend_paths=\(\n(.*?)\n\)", build_source, re.DOTALL)
        self.assertIsNotNone(manifest)
        payload = self.work / "backend"
        for relative in manifest.group(1).split():
            target = payload / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / relative, target)
        for primary, fallback, success, expected in (
            (200, 200, True, ["/primary"]),
            (503, 200, True, ["/primary", "/raw"]),
            (503, 404, False, ["/primary", "/raw"]),
        ):
            with self.subTest(primary=primary, fallback=fallback):
                Handler.requests.clear()
                Handler.routes["/primary"] = (primary, b"primary", 0)
                Handler.routes["/raw"] = (fallback, b"raw", 0)
                target = self.work / "prepared.tgz"
                target.write_bytes(b"existing")
                result = subprocess.run(
                    ["bash", "-c", 'set -euo pipefail; source "$1"; fetch_chart "$2" "$3" "$4"',
                     "test", str(payload / "scripts/lib/download.sh"), self.base + "/primary",
                     self.base + "/raw", str(target)], env=self.env,
                    text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=15)
                self.assertEqual(result.returncode == 0, success, result.stdout)
                self.assertEqual(Handler.requests, expected)
                self.assertEqual(target.read_bytes(), (b"primary" if primary == 200 else b"raw") if success else b"existing")
                self.assertEqual(list(self.work.glob("*.part.*")), [])

    def test_qdrant_overrides_and_airgap_source_selection(self):
        tasks = yaml.safe_load((ROOT / "src/solution/roles/eva_agent/tasks/dependencies.yaml").read_text())
        source_task, = [task for task in tasks if task.get("name") == "Resolve Qdrant chart source"]
        cases = [(False, "", "qdrant/qdrant"), (False, self.base + "/raw", "/work/eva-agent-qdrant/online-chart.tgz"),
                 (True, self.base + "/raw", "/offline/qdrant.tgz")]
        plays = []
        for offline, fallback, expected in cases:
            plays.append({"hosts": "localhost", "connection": "local", "gather_facts": False,
                          "vars": {"airgap_mode": offline, "eva_agent_qdrant_chart_fallback_url": fallback,
                                   "eva_agent_workdir": "/work", "eva_agent_offline_qdrant_chart_tgz": "/offline/qdrant.tgz"},
                          "tasks": [source_task, {"ansible.builtin.assert": {
                              "that": [f"eva_agent_qdrant_chart_source == '{expected}'"]}}]})
        path = self.work / "qdrant.yaml"
        path.write_text(yaml.safe_dump(plays))
        result = subprocess.run([self.ansible, "-i", "localhost,", str(path)], env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
        self.assertEqual(result.returncode, 0, result.stdout)

    def probe_qdrant_defaults(self, deployment, expected_fallback):
        tasks = yaml.safe_load((ROOT / "src/solution/roles/eva_agent/tasks/dependencies.yaml").read_text())
        selected = [task for task in tasks if task.get("name") in {
            "Initialize EVA Agent cache root", "Initialize EVA Agent offline directory",
            "Set EVA Agent dependency defaults", "Resolve Qdrant chart source"}]
        play = [{"hosts": "localhost", "connection": "local", "gather_facts": False,
                 "vars": {"eva_cache_root": "/cache", "eva_site_deploy_root": "/deploy",
                          "eva_agent_deploy_version": "3.4.0", "qdrant_chart_version": "1.18.2",
                          "eva_agent_vllm_chart_version": "3.4.0", "eva_agent_vllm_profile": "L40sx1",
                          "eva_agent_cluster_deploy": deployment,
                          "ansible_facts": {"env": {"HOME": "/home/fixture"}}},
                 "tasks": selected + [{"ansible.builtin.assert": {"that": [
                     f"eva_agent_qdrant_chart_fallback_url == '{expected_fallback}'",
                     "eva_agent_qdrant_chart_source == '/opt/eva-agent/3.4.0/eva-agent-qdrant/online-chart.tgz'"]}}]}]
        path = self.work / "nks-qdrant.yaml"
        path.write_text(yaml.safe_dump(play))
        result = subprocess.run([self.ansible, "-i", "localhost,", str(path)], env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_nks_qdrant_fallback_is_loaded_from_deployment_values(self):
        self.probe_qdrant_defaults({"qdrant_chart_fallback_url": self.base + "/raw"}, self.base + "/raw")

    def test_qdrant_raw_fallback_needs_no_installer_setting(self):
        self.probe_qdrant_defaults({},
                                  "https://raw.githubusercontent.com/spectrabrain/eva-agent-chart/chartmuseum/qdrant-1.18.2.tgz")


if __name__ == "__main__":
    unittest.main(verbosity=2)

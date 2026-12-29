"""GPU preparation contract tests; no real GPU or package mutations occur."""
import importlib.util
import json
import os
import pathlib
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import yaml

sys.dont_write_bytecode = True
ROOT = pathlib.Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location("gpu_prepare", ROOT / "src/infra/roles/gpu_prepare/files/prepare_gpu.py")
gpu = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(gpu)
MODEL_MAP = {"NVIDIA RTX PRO 6000 Blackwell": {"gpu_mig_mig_profile_id": "67", "gpu_mig_mig_instance_count": 4},
             "NVIDIA RTX PRO 5000 Blackwell": {"gpu_mig_mig_profile_id": "73", "gpu_mig_mig_instance_count": 2}}


class Device:
    def __init__(self, mode="Enabled", profiles=(), ci=(), names=None, slice_name="1g.24gb"):
        self.mode = mode
        self.profiles = list(profiles)
        self.ci = list(ci)
        self.slice_name = slice_name
        self.names = names or ["NVIDIA RTX PRO 6000 Blackwell"]
        self.busy = False
        self.pending_reboot = False
        self.display = "Disabled"
        self.calls = []
        self.mutations = []

    def run(self, *args, allow_failure=False):
        self.calls.append(args)
        stdout = ""
        if args[0] == "nvidia-smi":
            if "--query-gpu=index,uuid,name,mig.mode.current,display_mode" in args:
                stdout = "\n".join(f"{index}, GPU-{index}, {name}, {self.mode}, {self.display}" for index, name in enumerate(self.names))
            elif "-lgi" in args:
                stdout = "\n".join(f"| 0 MIG {self.slice_name} {profile} {index} {index * 3}:3 |" for index, profile in enumerate(self.profiles))
            elif "-lci" in args:
                stdout = "\n".join(f"| 0 {index} MIG {self.slice_name} 0 0 0:3 |" for index in self.ci)
            elif "--query-compute-apps=gpu_uuid,pid" in args:
                stdout = "GPU-0, 4321" if self.busy else ""
            elif "-mig" in args:
                self.mutations.append(args)
                if not self.pending_reboot:
                    self.mode = "Enabled"
            elif "-cgi" in args:
                self.mutations.append(args)
                self.profiles = args[args.index("-cgi") + 1].split(",")
                self.ci = list(range(len(self.profiles)))
            elif "-cci" in args:
                self.mutations.append(args)
                self.ci.append(int(args[args.index("-gi") + 1]))
            else:
                raise AssertionError("Unexpected device command: " + str(args))
        elif args[0] == "/selector":
            self.mutations.append(args)
            self.mode = "Disabled"
            self.display = "Disabled"
        elif args[:3] == ("systemctl", "stop", "display-manager.service"):
            self.mutations.append(args)
        else:
            raise AssertionError("Unexpected command: " + str(args))
        return subprocess.CompletedProcess(args, 0, stdout, "")


class GPUPreparationTests(unittest.TestCase):
    def apply(self, device, **kwargs):
        with patch.object(gpu, "run", device.run):
            return gpu.apply(MODEL_MAP, **kwargs)

    def test_ready_layout_is_reused_without_device_writes(self):
        device = Device(profiles=["67"] * 4, ci=range(4))
        device.busy = True
        result = self.apply(device, agent=True)
        self.assertTrue(result["ready"])
        self.assertFalse(result["changed"])
        self.assertEqual(device.mutations, [])

    def test_equivalent_slices_are_reused_whatever_their_profile_id(self):
        for profile, slice_name in (("14", "1g.24gb"), ("67", "1g.24gb-me"), ("47", "1g.24gb+gfx")):
            device = Device(profiles=[profile] * 4, ci=range(4), slice_name=slice_name)
            device.busy = True
            result = self.apply(device, agent=True)
            self.assertTrue(result["ready"])
            self.assertFalse(result["changed"])
            self.assertEqual(result["profile"], profile)
            self.assertEqual(device.mutations, [])

    def test_boot_unit_recreates_the_profile_that_was_in_use(self):
        # Run the real unit command: slices are gone after a reboot, and the
        # Release default (67) must not replace the profile the server used.
        tasks = yaml.safe_load((ROOT / "src/infra/roles/gpu_prepare/tasks/prepare.yaml").read_text(encoding="utf-8"))
        unit = next(task for task in tasks if task["name"] == "Ensure MIG survives target reboot")
        command = next(line for line in unit["ansible.builtin.copy"]["content"].splitlines() if line.startswith("ExecStart="))
        installed = self.apply(Device(profiles=["14"] * 4, ci=range(4)))
        command = command.replace("{{ eva_gpu_state.gpu.uuid }}", installed["gpu"]["uuid"])
        command = command.replace("{{ eva_gpu_state.profile }}", installed["profile"])
        self.assertNotIn("{{", command)
        device = Device()
        with tempfile.TemporaryDirectory() as directory:
            model_map = pathlib.Path(directory) / "models.json"
            model_map.write_text(json.dumps(MODEL_MAP))
            arguments = [str(model_map) if word == "/etc/eva/gpu-mig-models.json" else word for word in shlex.split(command)[1:]]
            with patch.object(gpu, "run", device.run), patch.object(sys, "argv", arguments), patch("builtins.print"):
                self.assertEqual(gpu.main(), 0)
        self.assertEqual(device.profiles, ["14"] * 4)
        self.assertEqual(len(device.mutations), 1)

    def test_fresh_gpu_enables_mig_and_creates_four_slices(self):
        device = Device(mode="Disabled")
        result = self.apply(device, agent=True)
        self.assertTrue(result["changed"])
        self.assertEqual(len(device.mutations), 2)
        self.assertIn("67,67,67,67", device.mutations[1])
        self.assertEqual(device.ci, [0, 1, 2, 3])
        self.assertFalse(any("-dgi" in call or "-dci" in call for call in device.calls))

    def test_empty_enabled_gpu_creates_instances(self):
        device = Device()
        self.apply(device)
        self.assertEqual(len(device.mutations), 1)
        self.assertIn("-cgi", device.mutations[0])

    def test_missing_compute_instances_are_filled_without_resetting_gi(self):
        device = Device(profiles=["67"] * 4, ci=[0, 2])
        self.apply(device)
        self.assertEqual(len(device.mutations), 2)
        self.assertTrue(all("-cci" in call for call in device.mutations))
        self.assertEqual(sorted(device.ci), list(range(4)))

    def test_conflicting_or_partial_gpu_partition_is_preserved(self):
        for profiles, slice_name in ((["67"], "1g.24gb-me"), (["14"] * 3, "1g.24gb"),
                                     (["5"] * 4, "2g.48gb"), (["5"] * 4, "1g.240gb"),
                                     (["67", "67", "14", "67"], "1g.24gb")):
            device = Device(profiles=profiles, slice_name=slice_name)
            with self.assertRaisesRegex(gpu.PreparationError, "Existing MIG layout"):
                self.apply(device)
            self.assertEqual(device.mutations, [])

    def test_invalid_compute_layout_is_preserved(self):
        device = Device(profiles=["67"] * 4, ci=[0, 0])
        with self.assertRaisesRegex(gpu.PreparationError, "compute instances"):
            self.apply(device)
        self.assertEqual(device.mutations, [])

    def test_workloads_are_not_killed_to_prepare_gpu(self):
        device = Device(mode="Disabled")
        device.busy = True
        with self.assertRaisesRegex(gpu.PreparationError, "workloads are running"):
            self.apply(device)
        self.assertEqual(device.mutations, [])

    def test_missing_selector_fails_before_device_writes(self):
        device = Device(mode="[N/A]")
        with self.assertRaisesRegex(gpu.PreparationError, "Display Mode Selector"):
            self.apply(device)
        self.assertEqual(device.mutations, [])

    def test_compute_mode_conversion_is_scoped_to_one_gpu(self):
        device = Device(mode="N/A")
        with patch.object(gpu.pathlib.Path, "is_file", return_value=True):
            self.apply(device, selector="/selector")
        self.assertEqual(device.mutations[0][0], "/selector")
        self.assertEqual(len(device.mutations), 3)

    def test_reboot_pending_stops_before_partitioning(self):
        device = Device(mode="Disabled")
        device.pending_reboot = True
        with self.assertRaisesRegex(gpu.PreparationError, "EVA_GPU_REBOOT_REQUIRED"):
            self.apply(device)
        self.assertEqual(len(device.mutations), 1)
        self.assertNotIn("-cgi", device.mutations[0])

    def test_graphics_mode_requires_selector_even_when_mig_reports_disabled(self):
        device = Device(mode="Disabled")
        device.display = "Enabled"
        with patch.object(gpu.pathlib.Path, "is_file", return_value=True):
            self.apply(device, selector="/selector")
        self.assertEqual(device.mutations[0], ("systemctl", "stop", "display-manager.service"))
        self.assertEqual(device.mutations[1][0], "/selector")

    def test_whole_gpu_profiles_never_enable_mig(self):
        for names in (["NVIDIA RTX A6000"], ["NVIDIA L40S"], ["NVIDIA L40S"] * 2,
                      ["NVIDIA RTX PRO 5000 Blackwell"] * 3,
                      ["NVIDIA RTX PRO 5000 Blackwell"] * 2, ["PRO 5000 Blackwell"] * 2,
                      ["NVIDIA RTX PRO 5000 72GB Blackwell"] * 2, ["PRO 5000 72GB Blackwell"] * 2):
            device = Device(mode="Disabled", names=names)
            self.assertFalse(self.apply(device, agent=True)["needs_mig"])
            self.assertEqual(device.mutations, [])

    def test_dual_gpu_profiles_preserve_existing_mig(self):
        for names in (["NVIDIA L40S"] * 2, ["NVIDIA RTX PRO 5000 72GB Blackwell"] * 2):
            device = Device(mode="Enabled", names=names)
            with self.assertRaisesRegex(gpu.PreparationError, "whole GPUs, but MIG is enabled"):
                self.apply(device, agent=True)
            self.assertEqual(device.mutations, [])

    def test_unsupported_counts_and_mixed_models_remain_rejected(self):
        for names in (["NVIDIA L40S"] * 3, ["NVIDIA RTX PRO 5000 Blackwell"] * 4,
                      ["NVIDIA L40S", "NVIDIA RTX PRO 5000 72GB Blackwell"]):
            device = Device(mode="Disabled", names=names)
            with self.assertRaisesRegex(gpu.PreparationError, "Unsupported Agent"):
                self.apply(device, agent=True)
            self.assertEqual(device.mutations, [])

    def test_pro6000_mig_opt_out_preserves_busy_whole_gpu_and_display_mode(self):
        for mode in ("Disabled", "N/A", "[N/A]", "[Not Supported]"):
            device = Device(mode=mode)
            device.busy = True
            device.display = "Enabled"
            state = self.apply(device, agent=True, mig_enabled=False)
            self.assertEqual(state["status"], "whole_gpu_ready")
            self.assertFalse(state["needs_mig"])
            self.assertEqual(device.mutations, [])
            self.assertEqual(len(device.calls), 1)

    def test_pro6000_explicit_mig_enable_still_prepares_four_slices(self):
        device = Device(mode="Disabled")
        state = self.apply(device, agent=True, mig_enabled=True)
        self.assertTrue(state["needs_mig"])
        self.assertEqual(device.profiles, ["67"] * 4)

    def test_pro6000_opt_out_preserves_existing_mig_and_unknown_modes(self):
        for mode in ("Enabled", "Unknown", ""):
            device = Device(mode=mode, profiles=["67"] * 4, ci=range(4))
            with self.assertRaises(gpu.PreparationError):
                self.apply(device, mig_enabled=False)
            self.assertEqual(device.mutations, [])

    def test_boot_restoration_honors_saved_mig_opt_out(self):
        device = Device(mode="Disabled")
        device.busy = True
        model_map = dict(MODEL_MAP, _eva_mig_enabled=False)
        with patch.object(gpu, "run", device.run):
            state = gpu.apply(model_map, expected_uuid="GPU-0")
        self.assertFalse(state["needs_mig"])
        self.assertEqual(device.mutations, [])

    def test_explicit_mig_selection_requires_the_selected_hardware(self):
        for names in (["NVIDIA RTX A6000"], ["NVIDIA L40S"], ["NVIDIA RTX PRO 6000 Blackwell"] * 2):
            for enabled in (False, True):
                device = Device(mode="Disabled", names=names)
                with self.assertRaisesRegex(gpu.PreparationError, "requires one supported"):
                    self.apply(device, mig_enabled=enabled)
                self.assertEqual(device.mutations, [])

    def test_pro5000_mig_model_map_does_not_trigger_agent_mig(self):
        device = Device(mode="Disabled", names=["NVIDIA RTX PRO 5000 Blackwell"])
        with self.assertRaisesRegex(gpu.PreparationError, "Unsupported Agent"):
            self.apply(device, agent=True)
        self.assertEqual(device.mutations, [])

    def test_saved_configuration_cannot_change_a_replacement_gpu(self):
        device = Device(mode="Disabled")
        with self.assertRaisesRegex(gpu.PreparationError, "UUID changed"):
            self.apply(device, expected_uuid="GPU-old")
        self.assertEqual(device.mutations, [])


class AirgapGPUInstallationTests(unittest.TestCase):
    """Run production Ansible gates; replace all system mutations with fixtures."""

    @classmethod
    def setUpClass(cls):
        if not shutil.which("ansible-playbook"):
            raise unittest.SkipTest("Ansible is required")

    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="eva-gpu-install-")
        self.addCleanup(temporary.cleanup)
        self.work = pathlib.Path(temporary.name)
        self.calls = self.work / "calls"
        self.state = self.work / "nvcc-version"
        self.fixture = self.work / "fixture"
        self.fixture.write_text(f'''#!{sys.executable}
import pathlib, sys
root = pathlib.Path({str(self.work)!r})
action = sys.argv[1]
if action == "smi":
    print("NVIDIA Open 580.178.04; kernel 6.17.0-1033-oem; CUDA Version: 13.0")
elif action == "smi-failed":
    raise SystemExit(1)
elif action == "nvcc":
    state = root / "nvcc-version"
    if not state.exists():
        raise SystemExit(2)
    print("Cuda compilation tools, release " + state.read_text() + ", Vfixture")
elif action == "install":
    with (root / "calls").open("a") as stream:
        stream.write("cuda-install\\n")
    if not (root / "broken-install").exists():
        (root / "nvcc-version").write_text("12.8")
elif action == "directories":
    # Even a stale directory must not count as a usable compiler.
    print("cuda-12.8")
else:
    raise SystemExit("UNEXPECTED_FIXTURE_ACTION: " + action)
''')
        self.fixture.chmod(0o755)
        self.variables = {
            "gpu_has_nvidia": True, "airgap_mode": True,
            "eva_cache_root": str(self.work / "cache"),
        }

    def execute(self, tasks, success=True, check_mode=False):
        playbook = self.work / "playbook.yaml"
        playbook.write_text(yaml.safe_dump([{
            "hosts": "localhost", "connection": "local", "gather_facts": False,
            "become": False, "vars": dict(self.variables, ansible_python_interpreter=sys.executable),
            "tasks": tasks,
        }]))
        command = ["ansible-playbook", "-i", "localhost,", str(playbook)]
        if check_mode:
            command.append("--check")
        result = subprocess.run(
            command,
            env=dict(os.environ, ANSIBLE_CONFIG=str(ROOT / "ansible.cfg"),
                     ANSIBLE_NOCOLOR="1", ANSIBLE_LOG_PATH=os.devnull),
            text=True, capture_output=True, timeout=90,
        )
        output = result.stdout + result.stderr
        self.assertEqual(result.returncode == 0, success, output)
        return output

    def driver_tasks(self):
        tasks = yaml.safe_load((ROOT / "src/infra/roles/gpu/tasks/driver.yaml").read_text())
        for task in tasks:
            if task.get("ansible.builtin.command") == "nvidia-smi":
                task["ansible.builtin.command"] = f"{self.fixture} smi"
            elif "ansible.builtin.shell" in task:
                task["ansible.builtin.shell"] = "printf ''"
            elif "ansible.builtin.debug" not in task:
                # Fail closed if healthy-driver handling ever reaches an install,
                # archive read, apt hold, file mutation, or driver parameter setup.
                for key in list(task):
                    if key.startswith("ansible.builtin."):
                        del task[key]
                task.pop("loop", None)
                task.pop("changed_when", None)
                task["ansible.builtin.fail"] = {"msg": "UNEXPECTED_DRIVER_MUTATION"}
        return tasks

    def cuda_tasks(self):
        source = (ROOT / "src/infra/roles/gpu/tasks/cuda.yaml").read_text()
        source = source.replace("/opt/eva-offline/", str(self.work) + "/")
        tasks = yaml.safe_load(source)

        def sandbox(items):
            for task in items:
                if "block" in task:
                    sandbox(task["block"])
                    continue
                if task.get("ansible.builtin.command") == "/usr/local/cuda-12.8/bin/nvcc --version":
                    task["ansible.builtin.command"] = f"{self.fixture} nvcc"
                elif "ansible.builtin.shell" in task:
                    task["ansible.builtin.shell"] = f"{self.fixture} directories"
                elif "ansible.builtin.unarchive" in task:
                    del task["ansible.builtin.unarchive"]
                    task["ansible.builtin.debug"] = {"msg": "fixture archive extracted"}
                elif "ansible.builtin.script" in task:
                    self.assertIn("install-unattended", task.pop("ansible.builtin.script")["cmd"])
                    task["ansible.builtin.command"] = f"{self.fixture} install"
                elif any(key in task for key in ("ansible.builtin.apt", "ansible.builtin.get_url")):
                    task.pop("ansible.builtin.apt", None)
                    task.pop("ansible.builtin.get_url", None)
                    task["ansible.builtin.fail"] = {"msg": "UNEXPECTED_ONLINE_PACKAGE_ACCESS"}
                else:
                    self.assertTrue(any(key in task for key in (
                        "ansible.builtin.stat", "ansible.builtin.file", "ansible.builtin.assert",
                        "ansible.builtin.debug", "ansible.builtin.set_fact")), task)
        sandbox(tasks)
        return tasks

    def test_healthy_driver_automatically_keeps_different_bundle_kernel_and_installs_cuda(self):
        archive = self.work / "cache/cuda/cuda-toolkit-12-8-repo.tar.gz"
        archive.parent.mkdir(parents=True)
        archive.write_text("fixture repository; no driver repository exists")
        # No gpu_skip_driver_update, driver package, kernel, or CUDA override.
        tasks = self.driver_tasks() + self.cuda_tasks()
        self.execute(tasks)
        self.assertEqual(self.state.read_text(), "12.8")
        self.assertEqual(self.calls.read_text(), "cuda-install\n")
        self.execute(tasks)
        self.assertEqual(self.calls.read_text(), "cuda-install\n")

    def test_existing_cuda_needs_no_repository_or_reinstall(self):
        self.state.write_text("12.8")
        self.execute(self.cuda_tasks())
        self.assertFalse(self.calls.exists())

    def test_no_gpu_needs_no_driver_or_cuda_repository(self):
        self.variables["gpu_has_nvidia"] = False
        self.execute(self.driver_tasks() + self.cuda_tasks())
        self.assertFalse(self.state.exists())
        self.assertFalse(self.calls.exists())

    def test_check_mode_does_not_probe_or_install_cuda(self):
        self.execute(self.driver_tasks() + self.cuda_tasks(), check_mode=True)
        self.assertFalse(self.state.exists())
        self.assertFalse(self.calls.exists())

    def test_wrong_version_nvcc_does_not_count_as_cuda_12_8(self):
        self.state.write_text("13.0")
        output = self.execute(self.cuda_tasks(), success=False)
        self.assertIn("CUDA offline repository is missing", output)
        self.assertFalse(self.calls.exists())

    def test_installer_success_without_usable_nvcc_is_not_accepted(self):
        archive = self.work / "cache/cuda/cuda-toolkit-12-8-repo.tar.gz"
        archive.parent.mkdir(parents=True)
        archive.write_text("fixture repository")
        (self.work / "broken-install").touch()
        self.execute(self.cuda_tasks(), success=False)
        self.assertEqual(self.calls.read_text(), "cuda-install\n")

    def test_preflight_honors_explicit_driver_preservation(self):
        self.variables["gpu_skip_driver_update"] = True
        tasks = yaml.safe_load((ROOT / "src/infra/roles/gpu_prepare/tasks/main.yaml").read_text())
        start = next(i for i, t in enumerate(tasks) if t.get("name") == "Check target driver availability")
        end = next(i for i, t in enumerate(tasks) if t.get("name") == "Prepare GPU layout on NVIDIA hosts")
        tasks = tasks[start:end]
        for task in tasks:
            if task.get("ansible.builtin.command") == "nvidia-smi":
                task["ansible.builtin.command"] = f"{self.fixture} smi-failed"
            elif "ansible.builtin.import_tasks" in task:
                del task["ansible.builtin.import_tasks"]
                task["ansible.builtin.fail"] = {"msg": "UNEXPECTED_DRIVER_MUTATION"}
        output = self.execute(tasks, success=False)
        self.assertNotIn("UNEXPECTED_DRIVER_MUTATION", output)
        self.assertIn("gpu_skip_driver_update", output)


class K3sPreparationTests(unittest.TestCase):
    def test_ready_local_node_needs_no_plugin_restart(self):
        calls = []
        def run(*args, **kwargs):
            calls.append(args)
            self.assertIn("nodes", args)
            value = {"items": [{"metadata": {"name": "local-gpu"}, "status": {"nodeInfo": {"machineID": "machine-local"}, "allocatable": {"nvidia.com/mig-2g.24gb": "4"}}}]}
            return subprocess.CompletedProcess(args, 0, json.dumps(value), "")
        with patch.object(gpu, "run", run), patch.object(gpu.pathlib.Path, "is_file", return_value=True), patch.object(gpu.pathlib.Path, "read_text", return_value="machine-local"):
            self.assertFalse(gpu.reconcile_k3s(required=True)["changed"])
        self.assertEqual(len(calls), 1)

    def test_reconcile_uses_local_node_and_restarts_only_its_device_plugin(self):
        def node(name, machine, count):
            return {"metadata": {"name": name}, "status": {"nodeInfo": {"machineID": machine}, "allocatable": {"nvidia.com/mig-2g.24gb": str(count)}}}
        local = node("local-gpu", "machine-local", 0)
        other = node("other-gpu", "machine-other", 4)
        writes = []
        calls = []
        ds = {"metadata": {"uid": "plugin-uid"}, "spec": {"template": {"spec": {"containers": [{"env": [{"name": "MIG_STRATEGY", "value": "mixed"}, {"name": "DEVICE_DISCOVERY_STRATEGY", "value": "nvml"}]}]}}}}
        def run(*args, **kwargs):
            calls.append(args)
            if "nodes" in args:
                value = {"items": [other, local]}
            elif "ds" in args:
                value = ds
            elif "pods" in args:
                self.assertIn("spec.nodeName=local-gpu", args)
                value = {"items": [{"metadata": {"name": "plugin-local", "ownerReferences": [{"uid": "plugin-uid"}]}},
                                   {"metadata": {"name": "vision-workload", "ownerReferences": [{"uid": "other-owner"}]}}]}
            elif "delete" in args:
                writes.append(args)
                value = {}
            elif "node" in args:
                self.assertIn("local-gpu", args)
                value = node("local-gpu", "machine-local", 4)
            else:
                raise AssertionError(args)
            return subprocess.CompletedProcess(args, 0, json.dumps(value), "")
        with patch.object(gpu, "run", run), patch.object(gpu.pathlib.Path, "is_file", return_value=True), patch.object(gpu.pathlib.Path, "read_text", return_value="machine-local"):
            result = gpu.reconcile_k3s(required=True)
        self.assertTrue(result["changed"])
        self.assertEqual(len(writes), 1)
        self.assertIn("plugin-local", writes[0])
        self.assertNotIn("vision-workload", writes[0])

    def test_before_infra_only_explicit_prepare_can_defer_k3s(self):
        with patch.object(gpu.pathlib.Path, "is_file", return_value=False):
            self.assertEqual(gpu.reconcile_k3s()["status"], "hardware_ready_k3s_pending")
            with self.assertRaisesRegex(gpu.PreparationError, "k3s is not ready"):
                gpu.reconcile_k3s(required=True)


if __name__ == "__main__":
    unittest.main(verbosity=2)

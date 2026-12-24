#!/usr/bin/env python3
"""Real local APT resolution, with every installation redirected to fixture state."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
INSTALLER = ROOT / 'src/infra/roles/base/files/install_offline_packages.sh'
TOOLKIT = ROOT / 'src/infra/roles/gpu/files/install_container_toolkit_offline.sh'
REPAIR = ROOT / 'scripts/install/repair_offline_debs.sh'
DOWNLOADER = ROOT / 'scripts/download/download_python_venv_debs.sh'
TOOLKIT_ROOTS = ['libnvidia-container1', 'libnvidia-container-tools',
                 'nvidia-container-toolkit-base', 'nvidia-container-toolkit']

QUERY = r'''
import json, os, sys
state = json.load(open(os.environ['FIXTURE_STATE']))
fmt = next(arg[3:] for arg in sys.argv if arg.startswith('-f='))
names = [arg for arg in sys.argv[1:] if not arg.startswith('-')]
if names:
    name = names[-1].split(':')[0]
    if name not in state:
        sys.exit(1)
    records = [state[name]]
else:
    records = list(state.values())
for row in records:
    values = {'binary:Package': row['Package'] + ':amd64', 'Version': row['Version'],
              'Architecture': row['Architecture'],
              'Status': row['Status'], 'db:Status-Status': row['Status'].split()[-1]}
    text = fmt
    for key, value in values.items():
        text = text.replace('${' + key + '}', value)
    sys.stdout.write(text.replace('\\t', '\t').replace('\\n', '\n'))
'''

APT = r'''
import json, os, pathlib, re, subprocess, sys
args = sys.argv[1:]
if 'check' in args:
    args = [arg.replace('Dir::State::status=/var/lib/dpkg/status',
                        'Dir::State::status=' + os.environ['FIXTURE_STATUS']) for arg in args]
if 'install' in args and '--simulate' not in args and '--download-only' not in args:
    assert 'Dir::State::status=/var/lib/dpkg/status' in args, args
    run = pathlib.Path(os.environ['APT_CONFIG']).parent
    plan = (run / 'plan.log').read_text()
    state = json.load(open(os.environ['FIXTURE_STATE']))
    changes = []
    for name, version in re.findall(r'^Inst (\S+)(?: \[[^\]]+\])? \((\S+)', plan, re.M):
        name = name.split(':')[0]
        matching = []
        for deb in pathlib.Path(os.environ['FIXTURE_BUNDLE']).glob('*.deb'):
            fields = subprocess.check_output(['dpkg-deb', '-f', str(deb), 'Package', 'Version'], text=True)
            if fields == 'Package: ' + name + '\nVersion: ' + version + '\n':
                matching.append(deb)
        assert len(matching) == 1, (name, version, matching)
        control = subprocess.check_output(['dpkg-deb', '-f', str(matching[0])], text=True)
        row = dict(line.split(': ', 1) for line in control.splitlines() if ': ' in line)
        row['Status'] = 'install ok installed'
        state[name] = row
        changes.append(name)
    pathlib.Path(os.environ['FIXTURE_STATE']).write_text(json.dumps(state))
    pathlib.Path(os.environ['FIXTURE_STATUS']).write_text(
        '\n\n'.join('\n'.join(k + ': ' + v for k, v in row.items()) for row in state.values()) + '\n')
    with open(os.environ['FIXTURE_CHANGES'], 'a') as stream:
        stream.write(json.dumps(changes) + '\n')
    print('Fixture-only package application:', ', '.join(changes))
    sys.exit(0)
os.execv(os.environ['REAL_APT'], [os.environ['REAL_APT']] + args)
'''


class PackageFixtures(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='eva-package-tests-')
        self.addCleanup(self.tmp.cleanup)
        self.work = Path(self.tmp.name)
        self.bundle = self.work / 'bundle'
        self.bundle.mkdir()
        self.bin = self.work / 'bin'
        self.bin.mkdir()
        self.state_path = self.work / 'state.json'
        self.status = self.work / 'status'
        self.changes_path = self.work / 'changes.jsonl'
        self.host_hash = hashlib.sha256(Path('/var/lib/dpkg/status').read_bytes()).hexdigest()
        self.env = dict(os.environ, PATH=str(self.bin) + ':' + os.environ['PATH'],
                        FIXTURE_STATE=str(self.state_path), FIXTURE_STATUS=str(self.status),
                        FIXTURE_BUNDLE=str(self.bundle), FIXTURE_CHANGES=str(self.changes_path),
                        REAL_APT=shutil.which('apt-get'))
        self.set_state({})

    def executable(self, name, body):
        script = self.bin / name
        script.write_text('#!' + sys.executable + '\n' + body)
        script.chmod(0o755)

    def set_state(self, state):
        self.state_path.write_text(json.dumps(state))
        self.status.write_text('\n\n'.join('\n'.join(k + ': ' + v for k, v in row.items())
                                         for row in state.values()) + ('\n' if state else ''))

    @staticmethod
    def installed(name, version, **fields):
        return {'Package': name, 'Version': version, 'Architecture': 'amd64',
                'Status': 'install ok installed', 'Maintainer': 'Fixture <test@example.invalid>',
                'Description': 'fixture', **fields}

    def deb(self, name, version='1', depends=None):
        build = self.work / ('build-' + name + '-' + version)
        (build / 'DEBIAN').mkdir(parents=True)
        control = self.installed(name, version)
        del control['Status']
        if depends:
            control['Depends'] = depends
        (build / 'DEBIAN/control').write_text(''.join(k + ': ' + v + '\n' for k, v in control.items()))
        output = self.bundle / (name + '_' + version + '_amd64.deb')
        subprocess.run(['dpkg-deb', '--build', str(build), str(output)],
                       check=True, stdout=subprocess.DEVNULL)
        return output

    def assert_host_unchanged(self):
        self.assertEqual(self.host_hash, hashlib.sha256(Path('/var/lib/dpkg/status').read_bytes()).hexdigest())


class OfflinePackagesTests(PackageFixtures):
    def setUp(self):
        super().setUp()
        self.executable('dpkg-query', QUERY)
        self.executable('apt-get', APT)
        self.executable('sudo', '''
import os, sys
assert sys.argv[1:3] == ['bash', ''' + repr(str(INSTALLER)) + '''], sys.argv
os.execvp('bash', sys.argv[1:])
''')
        dpkg = shutil.which('dpkg')
        self.executable('dpkg', '''
import os, sys
if sys.argv[1] == '--audit':
    sys.exit(0)
assert sys.argv[1] in ['--print-architecture', '--print-foreign-architectures', '--compare-versions'], sys.argv
os.execv(''' + repr(dpkg) + ''', [''' + repr(dpkg) + '''] + sys.argv[1:])
''')
        for tool in ('cp', 'cmp'):
            real = shutil.which(tool)
            self.executable(tool, '''
import os, sys
args = [os.environ['FIXTURE_STATUS'] if arg == '/var/lib/dpkg/status' else arg for arg in sys.argv[1:]]
os.execv(''' + repr(real) + ''', [''' + repr(real) + '''] + args)
''')

    def run_installer(self, roots, action='install', script=INSTALLER, approval=''):
        args = [str(self.bundle)] if script == TOOLKIT else [action, str(self.bundle), *roots]
        result = subprocess.run(['bash', str(script), *args], env=self.env, input=approval,
                                text=True, capture_output=True, timeout=30)
        for run in re.findall(r'Offline package logs: (\S+)', result.stdout):
            directory = Path(run)
            self.assertEqual(directory.parent, Path('/var/tmp'))
            self.assertTrue(directory.name.startswith('eva-offline-packages.'))
            self.addCleanup(shutil.rmtree, directory)
        self.assert_host_unchanged()
        return result

    def changes(self):
        if not self.changes_path.exists():
            return []
        return [name for line in self.changes_path.read_text().splitlines() for name in json.loads(line)]

    def test_toolkit_installs_only_required_roots_not_python_cache(self):
        state = {'libpython3.12t64': self.installed('libpython3.12t64', '3.12.3-1ubuntu0.18')}
        self.set_state(state)
        self.deb('libpython3.12t64', '3.12.3-1ubuntu0.17')
        self.deb('eva-unrelated')
        for name in TOOLKIT_ROOTS:
            self.deb(name)
        result = self.run_installer([], script=TOOLKIT)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(set(self.changes()), set(TOOLKIT_ROOTS))
        self.assertEqual(json.loads(self.state_path.read_text())['libpython3.12t64'], state['libpython3.12t64'])
        replay = self.run_installer([], script=TOOLKIT)
        self.assertEqual(replay.returncode, 0, replay.stdout + replay.stderr)
        self.assertNotIn('[CHANGED]', replay.stdout)
        self.assertEqual(len(self.changes()), 4)

    def test_older_installed_toolkit_is_not_upgraded(self):
        self.set_state({name: self.installed(name, '1') for name in TOOLKIT_ROOTS})
        for name in TOOLKIT_ROOTS:
            self.deb(name, '2')
        result = self.run_installer([], script=TOOLKIT)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.changes(), [])
        self.assertNotIn('[CHANGED]', result.stdout)

    def test_base_selects_dependency_closure_preserving_installed_curl(self):
        self.set_state({'curl': self.installed('curl', '1')})
        self.deb('curl', '2')
        self.deb('unzip', depends='curl (= 1)')
        self.deb('eva-unrelated')
        result = self.run_installer(['unzip', 'curl'])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.changes(), ['unzip'])

    def test_required_upgrade_is_rejected_before_any_mutation(self):
        self.set_state({'curl': self.installed('curl', '1')})
        self.deb('curl', '2')
        self.deb('unzip', depends='curl (>= 2)')
        result = self.run_installer(['unzip'])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.changes(), [])

    def broken_python(self):
        self.set_state({
            'libpython3.12-stdlib': self.installed('libpython3.12-stdlib', '3.12.3-1ubuntu0.18'),
            'libpython3.12t64': self.installed('libpython3.12t64', '3.12.3-1ubuntu0.17',
                                            Depends='libpython3.12-stdlib (= 3.12.3-1ubuntu0.17)'),
        })
        self.deb('libpython3.12t64', '3.12.3-1ubuntu0.18',
                 depends='libpython3.12-stdlib (= 3.12.3-1ubuntu0.18)')

    def test_preexisting_python_mismatch_is_not_repaired_automatically(self):
        self.broken_python()
        self.deb('unzip')
        result = self.run_installer(['unzip'])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.changes(), [])

    def test_explicit_repair_needs_approval_and_changes_only_selected_revision(self):
        self.broken_python()
        target = ['libpython3.12t64=3.12.3-1ubuntu0.18']
        plan = self.run_installer(target, action='plan', script=REPAIR)
        self.assertEqual(plan.returncode, 0, plan.stdout + plan.stderr)
        self.assertEqual(self.changes(), [])
        unapproved = self.run_installer(target, action='install', script=REPAIR, approval='NO\n')
        self.assertNotEqual(unapproved.returncode, 0)
        self.assertEqual(self.changes(), [])
        approved = self.run_installer(target, action='install', script=REPAIR, approval='REPAIR\n')
        self.assertEqual(approved.returncode, 0, approved.stdout + approved.stderr)
        self.assertEqual(self.changes(), ['libpython3.12t64'])

    def test_missing_dependency_and_ambiguous_input_stop_before_install(self):
        self.deb('unzip', depends='eva-missing-dependency')
        result = self.run_installer(['unzip'])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.changes(), [])
        self.deb('unzip', '2')
        result = self.run_installer(['unzip'])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('Multiple bundled versions', result.stdout + result.stderr)

    def test_repair_accepts_epochs_but_rejects_downgrades_and_foreign_updates(self):
        self.set_state({'eva-repair-epoch': self.installed('eva-repair-epoch', '1:1')})
        self.deb('eva-repair-epoch', '1:2')
        result = self.run_installer(['eva-repair-epoch=1:2'], script=REPAIR, approval='REPAIR\n')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.changes(), ['eva-repair-epoch'])
        downgrade = self.run_installer(['eva-repair-epoch=1:1'], action='plan', script=REPAIR)
        self.assertNotEqual(downgrade.returncode, 0)
        self.assertIn('does not allow downgrades', downgrade.stdout + downgrade.stderr)
        plan = self.work / 'foreign.plan'
        plan.write_text('Inst eva-repair-epoch:i386 [1:1] (1:2 local [i386])\n')
        foreign = subprocess.run(['bash', '-c', 'source "$1"; offline_validate_plan "$2" "$3" amd64',
                                  'test', str(INSTALLER), 'eva-repair-epoch=1:2', str(plan)],
                                 text=True, capture_output=True, timeout=10)
        self.assertNotEqual(foreign.returncode, 0)

    def test_protected_package_addition_is_rejected(self):
        self.deb('libc6', '99')
        self.deb('unzip', depends='libc6 (= 99)')
        result = self.run_installer(['unzip'])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('outside the approved scope', result.stdout + result.stderr)
        self.assertEqual(self.changes(), [])


class PythonDownloadTests(PackageFixtures):
    def setUp(self):
        super().setUp()
        self.roots = ['eva-python-venv', 'eva-python-runtime-venv', 'eva-python-pip', 'eva-python-setuptools']
        self.env.update(OUT_DIR=str(self.work / 'output'), EVA_PYTHON_APT_SOURCES=str(self.work / 'sources.list'))
        for index, name in enumerate(self.roots, 1):
            self.env['ROOT_PKG' + str(index)] = name
            self.deb(name, depends='libpython3.12-stdlib (= 99)')
        self.deb('libpython3.12-stdlib', '99')
        (self.work / 'sources.list').write_text('deb [trusted=yes] file:' + str(self.bundle) + ' ./\n')
        with (self.bundle / 'Packages').open('w') as output:
            subprocess.run(['dpkg-scanpackages', '.', '/dev/null'], cwd=self.bundle, stdout=output,
                           stderr=subprocess.DEVNULL, check=True)

    def download(self):
        result = subprocess.run(['bash', str(DOWNLOADER)], env=self.env,
                                text=True, capture_output=True, timeout=30)
        self.assert_host_unchanged()
        return result

    def test_empty_status_downloads_complete_closure_and_verified_hashes(self):
        result = self.download()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        output = self.work / 'output'
        self.assertEqual(len(list(output.glob('*.deb'))), 5)
        subprocess.run(['sha256sum', '--quiet', '-c', 'SHA256SUMS'], cwd=output, check=True)
        self.assertTrue((output / 'manifest.txt').exists())

    def test_missing_root_fails_without_publishing_a_complete_manifest(self):
        self.env['ROOT_PKG1'] = 'eva-missing-root'
        result = self.download()
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.work / 'output/manifest.txt').exists())

    def test_tampered_payload_is_rejected_before_publication(self):
        payload = self.bundle / 'libpython3.12-stdlib_99_amd64.deb'
        data = bytearray(payload.read_bytes())
        data[-1] ^= 1
        payload.write_bytes(data)
        result = self.download()
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.work / 'output/manifest.txt').exists())


class CudaCandidatesTests(PackageFixtures):
    def test_target_revision_selects_compatible_compiler_among_multiple_candidates(self):
        self.set_state({
            'gcc-13-base': self.installed('gcc-13-base', '1'),
            'cpp-13': self.installed('cpp-13', '1'),
            'libc6': self.installed('libc6', '1'),
        })
        for version in ('1', '2'):
            self.deb('gcc-13', version, depends='cpp-13 (= ' + version + '), libgcc-13-dev (= ' + version + ')')
            self.deb('libgcc-13-dev', version, depends='gcc-13-base (= ' + version + ')')
            self.deb('cpp-13', version)
        self.deb('libc6-dev', depends='libc6 (= 1)')
        with (self.bundle / 'Packages').open('w') as output:
            subprocess.run(['dpkg-scanpackages', '--multiversion', '.', '/dev/null'], cwd=self.bundle,
                           stdout=output, stderr=subprocess.DEVNULL, check=True)
        (self.work / 'empty').mkdir()
        (self.work / 'lists/partial').mkdir(parents=True)
        (self.work / 'archives/partial').mkdir(parents=True)
        (self.work / 'installed.tsv').write_text('gcc-13-base:amd64\t1\tinstalled\ncpp-13:amd64\t1\tinstalled\nlibc6:amd64\t1\tinstalled\n')
        (self.work / 'sources.list').write_text('deb [trusted=yes] file:' + str(self.bundle) + ' ./\n')
        (self.work / 'apt.conf').write_text(f'''
Dir::Etc::main "/dev/null";
Dir::Etc::parts "{self.work}/empty";
Dir::Etc::sourcelist "{self.work}/sources.list";
Dir::Etc::sourceparts "{self.work}/empty";
Dir::Etc::preferences "{self.work}/preferences";
Dir::Etc::preferencesparts "{self.work}/empty";
Dir::State::status "{self.status}";
Dir::State::lists "{self.work}/lists";
Dir::Cache::archives "{self.work}/archives";
Dir::Cache::pkgcache "";
Dir::Cache::srcpkgcache "";
Dir::Log "{self.work}";
APT::Architecture "amd64";
APT::Architectures {{ "amd64"; }};
''')
        result = subprocess.run(['bash', '-c', '''
set -euo pipefail
source "$1"
cuda_write_pins <"$2/installed.tsv" >"$2/preferences"
cuda_write_compiler_pins <"$2/installed.tsv" >>"$2/preferences"
export APT_CONFIG="$2/apt.conf"
apt-get -o APT::Update::Error-Mode=any update >"$2/update.log" 2>&1
apt-get --simulate --no-remove --no-install-recommends install gcc-13 libc6-dev >"$2/plan.log" 2>&1
cuda_validate_plan "$2/plan.log"
''', 'test', str(ROOT / 'src/infra/roles/gpu/files/install_cuda_offline.sh'), str(self.work)],
            text=True, capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr + (self.work / 'plan.log').read_text())
        plan = (self.work / 'plan.log').read_text()
        self.assertRegex(plan, r'(?m)^Inst gcc-13 \(1 ')
        self.assertRegex(plan, r'(?m)^Inst libgcc-13-dev \(1 ')
        self.assertNotRegex(plan, r'(?m)^Inst (cpp-13|gcc-13-base|libc6) ')
        self.assert_host_unchanged()


class CudaPreparationTests(PackageFixtures):
    def test_target_candidates_and_cached_closure_exclude_stale_archives(self):
        self.executable('curl', '''
import pathlib, sys
pathlib.Path(sys.argv[sys.argv.index('-o') + 1]).write_text('fixture signing key')
''')
        self.executable('gpg', '''
import pathlib, sys
if '--show-keys' in sys.argv:
    print('fpr:::::::::EB693B3035CD5710E231E123A4B469963BF863CC:')
else:
    pathlib.Path(sys.argv[sys.argv.index('-o') + 1]).write_text('fixture keyring')
''')
        self.executable('apt-get', r'''
import os, pathlib, re, sys
config = pathlib.Path(os.environ['APT_CONFIG']).read_text()
status = pathlib.Path(re.search(r'Dir::State::status "([^"]+)"', config)[1])
assert 'Version: ' + os.environ['FIXTURE_GCC_REVISION'] + '\n' in status.read_text()
preferences = pathlib.Path(re.search(r'Dir::Etc::preferences "([^"]+)"', config)[1]).read_text()
assert 'Package: gcc-13 gcc-13-*' in preferences
if 'install' in sys.argv:
    roots = sys.argv[sys.argv.index('install') + 1:]
    assert roots == ['cuda-toolkit-12-8=12.8.1-1'] + [
        p + '=' + os.environ['FIXTURE_GCC_REVISION']
        for p in ('gcc-13', 'g++-13', 'libgcc-13-dev', 'libstdc++-13-dev')], roots
    if '--simulate' in sys.argv:
        for spec in roots:
            package, version = spec.split('=')
            print('Inst ' + package + ' (' + version + ' fixture [amd64])')
            print('Conf ' + package + ' (' + version + ' fixture [amd64])')
    # No URIs: all required archives are already cached, as on a replay.
elif 'update' not in sys.argv:
    raise AssertionError(sys.argv)
''')
        build_work = self.work / 'cuda-work'
        archives = build_work / 'archives'
        archives.mkdir(parents=True)
        cache = self.work / 'cache'
        self.env.update(EVA_CUDA_WORK=str(build_work), EVA_CACHE_ROOT=str(cache),
                        EVA_CUDA_TARGET_STATUS=str(self.status))
        stale = self.deb('gcc-13', '2')
        shutil.copy(stale, archives / stale.name)
        toolkit = self.deb('cuda-toolkit-12-8', '12.8.1-1')
        shutil.copy(toolkit, archives / toolkit.name)
        for revision in ('1', '3'):
            with self.subTest(revision=revision):
                self.set_state({'gcc-13-base': self.installed('gcc-13-base', revision)})
                self.env['FIXTURE_GCC_REVISION'] = revision
                for name in ('gcc-13', 'g++-13', 'libgcc-13-dev', 'libstdc++-13-dev'):
                    payload = self.deb(name, revision)
                    shutil.copy(payload, archives / payload.name)
                result = subprocess.run(['bash', str(ROOT / 'scripts/download/build_cuda_toolkit_repo.sh'), 'download'],
                                        env=self.env, text=True, capture_output=True, timeout=30)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                with tarfile.open(cache / 'cuda/cuda-toolkit-12-8-repo.tar.gz') as archive:
                    debs = [Path(member.name).name for member in archive.getmembers() if member.name.endswith('.deb')]
                    self.assertEqual(len(debs), 5)
                    self.assertIn('gcc-13_' + revision + '_amd64.deb', debs)
                    self.assertNotIn('gcc-13_2_amd64.deb', debs)
                self.assert_host_unchanged()


if __name__ == '__main__':
    unittest.main()

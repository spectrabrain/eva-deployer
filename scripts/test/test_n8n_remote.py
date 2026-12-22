#!/usr/bin/env python3
"""Offline regression tests for n8n preparation and existing k3s installs."""
import base64
import copy
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import yaml

sys.dont_write_bytecode = True
ROOT = Path(__file__).resolve().parents[2]
ROLES = ROOT / 'src/solution/roles'
REGISTRY = 'harbor.test:32080'
PASSWORD = 'private-fixture-password-DO-NOT-PRINT'
spec = importlib.util.spec_from_file_location('registry_helper', ROLES / 'eva_k3s_registry/files/registry.py')
helper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(helper)

FAKE_KUBECTL = r'''
import json, os, pathlib, sys
state = pathlib.Path(os.environ['N8N_FIXTURE'])
args = sys.argv[1:]
with (state / 'calls.jsonl').open('a') as stream:
    stream.write(json.dumps(args) + '\n')
if args[:2] == ['get', 'nodes']:
    print('fixture-node Ready')
elif args == ['get', '--raw=/readyz']:
    print('ok')
elif args[:3] == ['get', 'crd', 'middlewares.traefik.io']:
    if os.environ.get('N8N_NO_CRD') == '1':
        print('Middleware CRD missing', file=sys.stderr)
        sys.exit(1)
    print('customresourcedefinition/middlewares.traefik.io')
elif 'get' in args and 'ingress' in args:
    if args[args.index('ingress') + 1] == '-o':
        items = []
        if os.environ.get('N8N_MANUAL_ROUTE') == '1':
            items = [{'metadata': {'name': 'n8n-manual'}, 'spec': {'rules': [
                {'http': {'paths': [{'path': '/n8n/'}]}}
            ]}}]
        print(json.dumps({'items': items}))
    elif args[1] == 'eva-app':
        print(os.environ.get('N8N_ENTRYPOINT', 'eva-h-32010'))
    elif os.environ.get('N8N_PROXY_COLLISION') == '1':
        print(json.dumps({'metadata': {'labels': {'app.kubernetes.io/managed-by': 'operator'}}}))
    elif os.environ.get('N8N_PROXY_MANAGED') == '1':
        print(json.dumps({'metadata': {'labels': {'app.kubernetes.io/managed-by': 'eva-deployer'}}}))
elif 'get' in args and 'middlewares.traefik.io' in args:
    print(json.dumps({'items': []}))
elif args[:5] == ['-n', 'kube-system', 'get', 'service', 'traefik']:
    print(json.dumps({'spec': {'ports': [{'port': 32010, 'targetPort': 'eva-http'}, {'port': 32443, 'targetPort': 32443}]}}))
elif args[:5] == ['-n', 'kube-system', 'get', 'deployment', 'traefik']:
    print(json.dumps({'spec': {'template': {'spec': {'containers': [{'args': [
        '--entrypoints.eva-h-32010.address=:8000/tcp', '--entrypoints.eva-s-32443.address=:32443/tcp'
    ], 'ports': [{'name': 'eva-http', 'containerPort': 8000}]}]}}}}))
elif 'delete' in args and ('ingress' in args or 'middlewares.traefik.io' in args):
    print('proxy resource deleted')
elif args[:2] == ['create', 'namespace']:
    print(json.dumps({'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': args[2]}}))
elif args[:2] == ['create', '-f']:
    doc = json.load(sys.stdin)
    if doc['kind'] == 'Secret':
        data = doc.pop('stringData')
        import base64
        doc['data'] = {k: base64.b64encode(v.encode()).decode() for k, v in data.items()}
        (state / 'secret.json').write_text(json.dumps(doc))
    elif doc['kind'] == 'Pod':
        assert doc['spec']['containers'][0]['imagePullPolicy'] == 'Always'
        doc['metadata']['name'] = 'eva-n8n-pull-fixture'
        (state / 'probe.json').write_text(json.dumps(doc))
    print(json.dumps(doc))
elif args[0] == 'apply':
    if args[-1] == '-':
        sys.stdin.read()
        print('namespace/n8n configured')
    else:
        assert (state / 'probe.json').exists(), 'Workload changed before pull verification'
        print('deployment.apps/n8n configured')
elif 'get' in args and 'secret' in args:
    if (state / 'secret.json').exists():
        print('secret/eva-harbor-pull' if args[-1] == 'name' else (state / 'secret.json').read_text())
elif 'get' in args and 'pod' in args:
    print('Failed' if os.environ.get('N8N_PROBE_FAIL') == '1' else 'Succeeded')
elif 'delete' in args and 'pod' in args:
    print('pod deleted')
elif 'rollout' in args:
    print('deployment/n8n successfully rolled out')
else:
    raise AssertionError(args)
'''


class RegistryTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='eva-registry-test-')
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.hosts_root = self.root / 'certs.d'
        self.hosts_root.mkdir()
        self.containerd = self.root / 'config.toml'
        self.containerd.write_text('[plugins."io.containerd.grpc.v1.cri".registry]\nconfig_path = ' + json.dumps(str(self.hosts_root)) + '\n')
        self.request = {'registry': REGISTRY, 'protocol': 'http', 'namespace': 'n8n',
                        'secret': 'eva-harbor-pull', 'containerd_config': str(self.containerd),
                        'config': {'configs': {REGISTRY: {'auth': {'username': 'pull-user', 'password': PASSWORD}}}}}

    def test_http_host_is_scoped_and_idempotent(self):
        other = self.hosts_root / 'other.test'
        other.mkdir()
        (other / 'hosts.toml').write_text('operator data')
        self.assertTrue(helper.prepare_transport(self.request))
        created = self.hosts_root / REGISTRY / 'hosts.toml'
        self.assertIn('http://' + REGISTRY, created.read_text())
        self.assertNotIn(PASSWORD, created.read_text())
        before = created.stat().st_mtime_ns
        self.assertFalse(helper.prepare_transport(self.request))
        self.assertEqual(before, created.stat().st_mtime_ns)
        self.assertEqual((other / 'hosts.toml').read_text(), 'operator data')

    def test_existing_conflicting_host_is_preserved(self):
        directory = self.hosts_root / REGISTRY
        directory.mkdir()
        hosts = directory / 'hosts.toml'
        hosts.write_text('server = "https://' + REGISTRY + '"\n')
        before = hosts.read_bytes()
        with self.assertRaises(ValueError):
            helper.prepare_transport(self.request)
        self.assertEqual(before, hosts.read_bytes())

    def test_existing_k3s_host_with_v2_path_is_reused(self):
        directory = self.hosts_root / REGISTRY
        directory.mkdir()
        hosts = directory / 'hosts.toml'
        hosts.write_text('server = "https://' + REGISTRY + '/v2"\n[host."http://' + REGISTRY + '/v2"]\ncapabilities = ["pull", "resolve"]\n')
        before = hosts.read_bytes()
        self.assertFalse(helper.prepare_transport(self.request))
        self.assertEqual(before, hosts.read_bytes())

    def test_containerd_v2_and_existing_https_mirror(self):
        self.containerd.write_text('[plugins."io.containerd.cri.v1.images".registry]\nconfig_path = ' + json.dumps(str(self.hosts_root)) + '\n')
        self.assertTrue(helper.prepare_transport(self.request))
        request = copy.deepcopy(self.request)
        request['protocol'] = ''
        request['config']['mirrors'] = {REGISTRY: {'endpoint': ['https://' + REGISTRY]}}
        self.assertEqual(helper.selected_endpoint(request), 'https://' + REGISTRY)
        self.assertFalse(helper.prepare_transport(request))

    def test_missing_active_config_and_symlink_are_rejected(self):
        self.containerd.write_text('version = 2\n')
        with self.assertRaises(ValueError):
            helper.prepare_transport(self.request)
        (self.hosts_root / REGISTRY).symlink_to(self.root)
        self.containerd.write_text('[plugins."io.containerd.grpc.v1.cri".registry]\nconfig_path = ' + json.dumps(str(self.hosts_root)) + '\n')
        with self.assertRaises(ValueError):
            helper.prepare_transport(self.request)

    @staticmethod
    def pull_secret(auths):
        return {'type': 'kubernetes.io/dockerconfigjson', 'data': {
            '.dockerconfigjson': base64.b64encode(json.dumps({'auths': auths}).encode()).decode()}}

    def test_existing_secret_for_registry_is_kept_without_credentials(self):
        self.request['config'] = {}
        secret = self.pull_secret({REGISTRY: {'auth': 'operator-managed'}, 'other.test': {'auth': 'other'}})
        before = copy.deepcopy(secret)
        with patch.object(helper, 'kubectl', return_value=secret) as command:
            self.assertFalse(helper.prepare_secret(self.request))
            self.assertEqual(command.call_count, 1)
        self.assertEqual(before, secret)

    def test_identical_secret_is_not_rewritten(self):
        encoded = base64.b64encode(('pull-user:' + PASSWORD).encode()).decode()
        with patch.object(helper, 'kubectl', return_value=self.pull_secret({REGISTRY: {'auth': encoded}})) as command:
            self.assertFalse(helper.prepare_secret(self.request))
            self.assertEqual(command.call_count, 1)

    def test_secret_for_another_harbor_is_replaced(self):
        helper.NOTICES.clear()
        stale = self.pull_secret({'old-harbor.test:32080': {'auth': 'old'}})
        with patch.object(helper, 'kubectl', side_effect=[stale, {}, {}]) as command:
            self.assertTrue(helper.prepare_secret(self.request))
        calls = command.call_args_list
        self.assertEqual(calls[1].args, ('-n', 'n8n', 'delete', 'secret', 'eva-harbor-pull', '--ignore-not-found'))
        created = calls[2].kwargs['document']
        self.assertEqual(set(json.loads(created['stringData']['.dockerconfigjson'])['auths']), {REGISTRY})
        self.assertEqual(created['metadata']['labels'], {'app.kubernetes.io/managed-by': 'eva-deployer'})
        self.assertEqual(helper.NOTICES, ['Replaced pull Secret n8n/eva-harbor-pull with credentials for ' + REGISTRY])
        self.assertNotIn(PASSWORD, ' '.join(helper.NOTICES))

    def test_secret_for_another_harbor_is_removed_for_public_project(self):
        helper.NOTICES.clear()
        self.request['config'] = {}
        stale = self.pull_secret({'old-harbor.test:32080': {'auth': 'old'}})
        with patch.object(helper, 'kubectl', side_effect=[stale, {}]) as command:
            self.assertTrue(helper.prepare_secret(self.request))
        self.assertEqual(command.call_count, 2)
        self.assertEqual(command.call_args.args[2:4], ('delete', 'secret'))
        self.assertIn('Removed pull Secret n8n/eva-harbor-pull', helper.NOTICES[0])

    def test_secret_uses_exact_target_auth_and_private_stdin(self):
        with patch.object(helper, 'kubectl', side_effect=[{}, {}]) as command:
            self.assertTrue(helper.prepare_secret(self.request))
            created = command.call_args.kwargs['document']
            config = json.loads(created['stringData']['.dockerconfigjson'])
            self.assertEqual(set(config['auths']), {REGISTRY})
            self.assertEqual(base64.b64decode(config['auths'][REGISTRY]['auth']).decode(), 'pull-user:' + PASSWORD)
            self.assertNotIn(PASSWORD, ' '.join(command.call_args.args))

    def test_incompatible_secret_and_partial_credentials_are_rejected(self):
        with patch.object(helper, 'kubectl', return_value={'type': 'Opaque'}) as command:
            with self.assertRaisesRegex(helper.HelperError, 'n8n/eva-harbor-pull exists with type'):
                helper.prepare_secret(self.request)
            self.assertEqual(command.call_count, 1)  # never deleted
        self.request['config'] = {}
        self.request['username'] = 'only-user'
        with patch.object(helper, 'kubectl', return_value={}):
            with self.assertRaises(ValueError):
                helper.prepare_secret(self.request)

    def test_failure_reason_is_reported_without_credentials(self):
        request = copy.deepcopy(self.request)
        request['config']['mirrors'] = {REGISTRY: {'endpoint': ['https://' + REGISTRY]}}
        stderr = io.StringIO()
        with patch.object(sys, 'stdin', io.StringIO(json.dumps(request))), patch.object(sys, 'stderr', stderr), \
                patch.object(helper, 'kubectl', return_value={}):
            self.assertEqual(helper.main(), 1)
        self.assertIn('registries.yaml mirror for ' + REGISTRY + ' uses https://' + REGISTRY, stderr.getvalue())
        self.assertNotIn(PASSWORD, stderr.getvalue())

    def test_no_credentials_can_use_public_or_active_node_auth(self):
        self.request['config'] = {}
        with patch.object(helper, 'kubectl', return_value={}):
            self.assertFalse(helper.prepare_secret(self.request))


class N8nAnsibleTests(unittest.TestCase):
    def setUp(self):
        RegistryTests.setUp(self)
        self.playbook = os.environ.get('ANSIBLE_PLAYBOOK') or shutil.which('ansible-playbook') or str(ROOT / '.venv/bin/ansible-playbook')
        self.assertTrue(Path(self.playbook).is_file(), 'ansible-playbook is required')
        self.bin = self.root / 'bin'
        self.bin.mkdir()
        tool = self.bin / 'kubectl'
        tool.write_text('#!' + sys.executable + '\n' + FAKE_KUBECTL)
        tool.chmod(0o755)
        k3s = self.bin / 'k3s'
        k3s.write_text('#!/bin/sh\nshift\nexec kubectl "$@"\n')
        k3s.chmod(0o755)
        self.registry_config = self.root / 'registries.yaml'
        self.registry_config.write_text(yaml.safe_dump(self.request['config']))
        self.env = os.environ.copy()
        self.env.update({'PATH': str(self.bin) + os.pathsep + self.env.get('PATH', ''),
                         'ANSIBLE_ROLES_PATH': str(ROLES), 'N8N_FIXTURE': str(self.root),
                         'ANSIBLE_NOCOLOR': '1', 'ANSIBLE_LOCAL_TEMP': str(self.root / 'ansible')})

    def registry_precondition(self):
        kubeconfig = self.root / 'k3s.yaml'
        kubeconfig.write_text('fixture kubeconfig')
        # Simulate the k3s restart regenerating certs.d from registries.yaml.
        # Never invoke a real host service during the Ansible regression test.
        restart = self.root / 'restart.py'
        restart.write_text(r'''
import json, os, pathlib, yaml
root = pathlib.Path(os.environ['N8N_FIXTURE'])
with (root / 'calls.jsonl').open('a') as stream:
    stream.write(json.dumps(['restart-k3s']) + '\n')
config = yaml.safe_load((root / 'registries.yaml').read_text())
for registry, mirror in config.get('mirrors', {}).items():
    hosts = root / 'certs.d' / registry / 'hosts.toml'
    hosts.parent.mkdir(parents=True, exist_ok=True)
    endpoint = mirror['endpoint'][0]
    hosts.write_text('server = ' + json.dumps(endpoint) + '\n[host.' + json.dumps(endpoint) + ']\ncapabilities = ["pull", "resolve"]\n')
''')
        registry_tasks = yaml.safe_load((ROOT / 'src/infra/roles/k3s/tasks/registry.yaml').read_text())
        for task in registry_tasks[0]['block']:
            if 'ansible.builtin.service' in task:
                del task['ansible.builtin.service']
                task['ansible.builtin.command'] = {'argv': [sys.executable, str(restart)]}
        fixture_role = self.root / 'k3s-fixture'
        (fixture_role / 'tasks').mkdir(parents=True)
        (fixture_role / 'tasks/registry.yaml').write_text(yaml.safe_dump(registry_tasks, sort_keys=False))
        source = ROOT / 'src/infra/roles/precondition/tasks'
        registry_precondition = yaml.safe_load((source / 'registry.yaml').read_text())
        registry_precondition[1]['ansible.builtin.include_role']['name'] = str(fixture_role)
        precondition_file = self.root / 'precondition-registry.yaml'
        precondition_file.write_text(yaml.safe_dump(registry_precondition, sort_keys=False))
        task = next(task for task in yaml.safe_load((source / 'host.yaml').read_text())
                    if task['name'] == 'Prepare existing target k3s registry access')
        task['ansible.builtin.import_tasks'] = str(precondition_file)
        return task

    def run_role(self, mode='remote_repository', fail=False, overrides=None, precondition=False, expect_failure=False):
        tasks = yaml.safe_load((ROLES / 'n8n/tasks/main.yaml').read_text())
        stop = next(index for index, task in enumerate(tasks) if task['name'] == 'Wait for n8n API endpoint to become reachable')
        tasks = tasks[:stop]
        manifest = self.root / 'n8n.yaml'
        for task in tasks:
            if task['name'] == 'Render n8n k3s manifest':
                task['ansible.builtin.copy']['dest'] = str(manifest)
            if task['name'] == 'Apply n8n k3s manifest':
                task['ansible.builtin.command']['cmd'] = 'kubectl apply -f ' + str(manifest)
            if task['name'] == 'Validate optional n8n proxy manifest against the cluster':
                task['ansible.builtin.command']['cmd'] = 'kubectl apply --dry-run=server -f ' + str(manifest)
            if 'ansible.builtin.include_tasks' in task:
                task['ansible.builtin.include_tasks'] = str(ROLES / 'n8n/tasks' / task['ansible.builtin.include_tasks'])
        variables = {'repository_mode': mode, 'repository_registry': REGISTRY, 'repository_project': 'eva',
                     'ansible_default_ipv4': {'address': '192.0.2.75'}, 'eva_site_config_root': str(self.root),
                     'eva_registry_config_path': str(self.registry_config),
                     'eva_registry_kubeconfig': str(self.root / 'k3s.yaml'),
                     'eva_registry_containerd_config': str(self.containerd),
                     'eva_registry_helper_path': str(self.root / 'registry.py')}
        variables.update(overrides or {})
        tasks.append({'ansible.builtin.assert': {'that': ['n8n_api_base_url == fixture_expected_api']},
                      'when': 'fixture_expected_api is defined'})
        plays = [{'hosts': 'all', 'gather_facts': False, 'vars': variables,
                  'tasks': ([self.registry_precondition()] if precondition else [])
                           + [{'ansible.builtin.include_vars': {'file': str(ROOT / 'src/solution/version.yaml')}}] + tasks}]
        source = self.root / 'play.yaml'
        source.write_text(yaml.safe_dump(plays, sort_keys=False))
        environment = self.env.copy()
        if fail:
            environment['N8N_PROBE_FAIL'] = '1'
        result = subprocess.run([self.playbook, '-i', 'server-a,', '-c', 'local', str(source)], env=environment,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=80)
        self.assertNotIn(PASSWORD, result.stdout)
        self.last_output = result.stdout
        if fail or expect_failure:
            self.assertNotEqual(result.returncode, 0, result.stdout)
        else:
            self.assertEqual(result.returncode, 0, result.stdout)
        return list(yaml.safe_load_all(manifest.read_text())) if manifest.exists() else []

    def test_install_precondition_replaces_stale_https_mirror_before_n8n_pull(self):
        existing = copy.deepcopy(self.request['config'])
        existing['mirrors'] = {REGISTRY: {'endpoint': ['https://' + REGISTRY]},
                               'other.test': {'endpoint': ['https://other.test']}}
        existing['configs']['other.test'] = {'tls': {'insecure_skip_verify': False},
                                             'auth': {'username': 'operator', 'password': 'other-private'}}
        self.registry_config.write_text(yaml.safe_dump(existing))
        directory = self.hosts_root / REGISTRY
        directory.mkdir()
        (directory / 'hosts.toml').write_text('server = "https://' + REGISTRY + '"\n')
        self.run_role(overrides={'repository_protocol': 'http'}, precondition=True)
        merged = yaml.safe_load(self.registry_config.read_text())
        self.assertEqual(merged['mirrors'][REGISTRY]['endpoint'], ['http://' + REGISTRY])
        self.assertTrue(merged['configs'][REGISTRY]['tls']['insecure_skip_verify'])
        self.assertEqual(merged['configs'][REGISTRY]['auth'], existing['configs'][REGISTRY]['auth'])
        self.assertEqual(merged['configs']['other.test'], existing['configs']['other.test'])
        self.assertEqual(merged['mirrors']['other.test'], existing['mirrors']['other.test'])
        calls = [json.loads(line) for line in (self.root / 'calls.jsonl').read_text().splitlines()]
        self.assertEqual(calls.count(['restart-k3s']), 1)
        self.assertLess(calls.index(['restart-k3s']), next(index for index, call in enumerate(calls) if 'get' in call and 'secret' in call))
        self.assertIn(['get', '--raw=/readyz'], calls)

    def test_install_precondition_leaves_online_target_registries_unchanged(self):
        before = self.registry_config.read_bytes()
        (self.root / 'probe.json').write_text('{}')
        self.run_role('online_repository', precondition=True)
        self.assertEqual(before, self.registry_config.read_bytes())
        self.assertNotIn('restart-k3s', (self.root / 'calls.jsonl').read_text())

    def test_install_precondition_reuses_current_settings_without_restart(self):
        existing = copy.deepcopy(self.request['config'])
        existing['mirrors'] = {REGISTRY: {'endpoint': ['http://' + REGISTRY]}}
        existing['configs'][REGISTRY]['tls'] = {'insecure_skip_verify': True}
        self.registry_config.write_text(yaml.safe_dump(existing))
        self.run_role(overrides={'repository_protocol': 'http'}, precondition=True)
        self.assertEqual(yaml.safe_load(self.registry_config.read_text()), existing)
        self.assertNotIn('restart-k3s', (self.root / 'calls.jsonl').read_text())

    def test_remote_role_uses_harbor_and_keeps_pvc_settings(self):
        documents = self.run_role()
        deployment = next(doc for doc in documents if doc['kind'] == 'Deployment')
        self.assertEqual(deployment['spec']['strategy']['type'], 'Recreate')
        pod = deployment['spec']['template']['spec']
        container = pod['containers'][0]
        self.assertEqual(container['image'], REGISTRY + '/eva/n8n:2.32.7')
        self.assertEqual(pod['securityContext']['fsGroup'], 1000)
        self.assertEqual(pod['imagePullSecrets'], [{'name': 'eva-harbor-pull'}])
        env = {item['name']: item['value'] for item in container['env']}
        self.assertEqual(env['WEBHOOK_URL'], 'http://192.0.2.75:30678/')
        self.assertEqual(env['N8N_HOST'], '192.0.2.75')
        self.assertEqual(container['readinessProbe']['httpGet']['path'], '/healthz/readiness')
        self.assertEqual(documents[0]['spec']['resources']['requests']['storage'], '20Gi')
        self.assertEqual(documents[-1]['spec']['ports'][0]['nodePort'], 30678)
        registry = yaml.safe_load(self.registry_config.read_text())
        self.assertEqual(registry['configs'], self.request['config']['configs'])
        self.assertEqual(registry['mirrors'][REGISTRY]['endpoint'], ['http://' + REGISTRY])

    def test_optional_proxy_preserves_nodeport_and_uses_public_subpath(self):
        documents = self.run_role(overrides={
            'n8n_traefik_enabled': True, 'n8n_public_host': 'n8n.example.com',
            'n8n_api_host': '192.0.2.75', 'n8n_path': '/tools/n8n/',
            'fixture_expected_api': 'http://192.0.2.75:32010/tools/n8n',
        })
        deployment = next(doc for doc in documents if doc['kind'] == 'Deployment')
        container = deployment['spec']['template']['spec']['containers'][0]
        env = {item['name']: item['value'] for item in container['env']}
        self.assertEqual(env['N8N_PATH'], '/tools/n8n/')
        self.assertEqual(env['N8N_PROXY_HOPS'], '1')
        self.assertEqual(env['N8N_EDITOR_BASE_URL'], 'http://n8n.example.com:32010/tools/n8n/')
        self.assertEqual(env['WEBHOOK_URL'], env['N8N_EDITOR_BASE_URL'])
        self.assertEqual(container['readinessProbe']['httpGet']['path'], '/healthz/readiness')
        service = next(doc for doc in documents if doc['kind'] == 'Service')
        self.assertEqual(service['spec']['ports'][0]['nodePort'], 30678)
        ingress = next(doc for doc in documents if doc['kind'] == 'Ingress')
        self.assertEqual(ingress['metadata']['annotations']['traefik.ingress.kubernetes.io/router.entrypoints'], 'eva-h-32010')
        self.assertEqual(ingress['spec']['rules'][0]['http']['paths'][0]['path'], '/tools/n8n')
        strip = next(doc for doc in documents if doc['kind'] == 'Middleware' and 'stripPrefix' in doc['spec'])
        self.assertEqual(strip['spec']['stripPrefix']['prefixes'], ['/tools/n8n'])

    def test_optional_https_proxy_uses_existing_tls_secret(self):
        documents = self.run_role(overrides={'n8n_traefik_enabled': True, 'n8n_protocol': 'https',
            'n8n_traefik_port': 32443, 'n8n_traefik_entrypoint': 'eva-s-32443',
            'n8n_traefik_tls_secret': 'existing-n8n-tls',
            'fixture_expected_api': 'https://192.0.2.75:32443/n8n'})
        ingress = next(doc for doc in documents if doc['kind'] == 'Ingress')
        self.assertEqual(ingress['spec']['tls'], [{'secretName': 'existing-n8n-tls'}])
        self.assertEqual(ingress['metadata']['annotations']['traefik.ingress.kubernetes.io/router.tls'], 'true')

    def test_optional_proxy_rejects_invalid_paths_missing_crd_and_operator_resources(self):
        self.run_role(overrides={'n8n_traefik_enabled': True, 'n8n_path': '/n8n/../'},
                      expect_failure=True)
        self.assertIn('slash-terminated subpath', self.last_output)
        self.env['N8N_NO_CRD'] = '1'
        self.run_role(overrides={'n8n_traefik_enabled': True}, expect_failure=True)
        self.assertIn('Middleware CRD missing', self.last_output)
        self.env.pop('N8N_NO_CRD')
        self.env['N8N_PROXY_COLLISION'] = '1'
        self.run_role(overrides={'n8n_traefik_enabled': True}, expect_failure=True)
        self.assertIn('not managed by eva-deployer', self.last_output)
        self.env.pop('N8N_PROXY_COLLISION')
        self.env['N8N_MANUAL_ROUTE'] = '1'
        self.run_role(overrides={'n8n_traefik_enabled': True}, expect_failure=True)
        self.assertIn('already publishes', self.last_output)

    def test_disabling_proxy_removes_only_managed_resources_and_restores_nodeport_urls(self):
        self.env['N8N_PROXY_MANAGED'] = '1'
        documents = self.run_role(overrides={'fixture_expected_api': 'http://192.0.2.75:30678'})
        self.assertEqual({doc['kind'] for doc in documents}, {'PersistentVolumeClaim', 'Deployment', 'Service'})
        container = documents[1]['spec']['template']['spec']['containers'][0]
        env = {item['name']: item['value'] for item in container['env']}
        self.assertNotIn('N8N_PATH', env)
        self.assertEqual(env['WEBHOOK_URL'], 'http://192.0.2.75:30678/')
        calls = [json.loads(line) for line in (self.root / 'calls.jsonl').read_text().splitlines()]
        deletions = [call for call in calls if 'delete' in call and ('ingress' in call or 'middlewares.traefik.io' in call)]
        self.assertEqual(len(deletions), 2)
        self.assertTrue(all('-eva-' in ' '.join(call) for call in deletions))
        self.assertFalse(any('n8n-manual' in ' '.join(call) for call in calls))

    def test_optional_proxy_rejects_missing_ports_and_ambiguous_or_unknown_entrypoints(self):
        for overrides, message in [
            ({'n8n_traefik_port': 32011}, 'not exposed'),
            ({'n8n_traefik_entrypoint': 'web,other'}, 'one existing entrypoint'),
            ({'n8n_traefik_entrypoint': 'unknown'}, 'not configured'),
            ({'n8n_traefik_port': 32443, 'n8n_traefik_entrypoint': 'eva-h-32010'}, 'not configured'),
        ]:
            with self.subTest(overrides=overrides):
                self.run_role(overrides={'n8n_traefik_enabled': True, **overrides}, expect_failure=True)
                self.assertIn(message, self.last_output)

    def test_infra_registry_merge_preserves_credentials_tls_and_other_mirrors(self):
        existing = {'mirrors': {'other.test': {'endpoint': ['https://other.test']}},
                    'configs': {REGISTRY: {'auth': {'username': 'operator', 'password': PASSWORD},
                                           'tls': {'ca_file': '/etc/operator-ca.pem'}},
                                'other.test': {'auth': {'username': 'other', 'password': 'preserve'}}}}
        self.registry_config.write_text(yaml.safe_dump(existing))
        tasks = yaml.safe_load((ROOT / 'src/infra/roles/k3s/tasks/registry.yaml').read_text())
        for task in tasks[0]['block']:
            if 'ansible.builtin.service' in task:
                del task['ansible.builtin.service']
                task['ansible.builtin.set_fact'] = {'fixture_restart_count': '{{ (fixture_restart_count | default(0) | int) + 1 }}'}
        plays = [{'hosts': 'all', 'gather_facts': False,
                  'vars': {'repository_registry': REGISTRY, 'eva_registry_config_path': str(self.registry_config)},
                  'tasks': tasks + copy.deepcopy(tasks) + [{'ansible.builtin.assert': {'that': ['fixture_restart_count | int == 1']}}]}]
        source = self.root / 'infra.yaml'
        source.write_text(yaml.safe_dump(plays, sort_keys=False))
        result = subprocess.run([self.playbook, '-i', 'server-a,', '-c', 'local', str(source)], env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=40)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertNotIn(PASSWORD, result.stdout)
        merged = yaml.safe_load(self.registry_config.read_text())
        expected_configs = copy.deepcopy(existing['configs'])
        expected_configs[REGISTRY]['tls']['insecure_skip_verify'] = True
        self.assertEqual(merged['configs'], expected_configs)
        self.assertEqual(merged['mirrors']['other.test'], existing['mirrors']['other.test'])

    def test_closed_network_precondition_skips_all_external_probes(self):
        tasks = yaml.safe_load((ROOT / 'src/infra/roles/precondition/tasks/host.yaml').read_text())
        selected = []
        for task in tasks:
            if task['name'] in ['Set infra check parameters', 'Select external connectivity probes for the repository mode',
                                'Build AWS CLI download report']:
                selected.append(task)
            elif task['name'] in ['Check public outbound connectivity and fetch public IP',
                                  'Resolve DNS for external service domains', 'Check TCP 443 connectivity for external services',
                                  'Check HTTPS HEAD for external services', 'Check AWS CLI installer partial download']:
                task = {key: value for key, value in task.items() if not key.startswith('ansible.builtin.') and key != 'args'}
                task['ansible.builtin.fail'] = {'msg': 'Remote target attempted an external network probe'}
                selected.append(task)
        source = self.root / 'precondition.yaml'
        source.write_text(yaml.safe_dump([{'hosts': 'all', 'gather_facts': False,
            'vars': {'repository_mode': 'remote_repository', 'eva_site_config_root': str(self.root)},
            'tasks': selected + [{'ansible.builtin.assert': {'that': ['infra_check_urls | length == 0',
                                                                     'infra_aws_cli_download_report.skipped']}}]}], sort_keys=False))
        result = subprocess.run([self.playbook, '-i', 'server-a,', '-c', 'local', str(source)], env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=40)
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_online_image_selection_and_explicit_host(self):
        # The online path has no Harbor preflight Pod.
        (self.root / 'probe.json').write_text('{}')
        documents = self.run_role('online_repository', overrides={'n8n_public_host': 'n8n.example.com'})
        pod = documents[1]['spec']['template']['spec']
        self.assertEqual(pod['containers'][0]['image'], 'docker.n8n.io/n8nio/n8n:2.32.7')
        self.assertEqual(pod['imagePullSecrets'], [])
        calls = (self.root / 'calls.jsonl').read_text()
        self.assertNotIn('eva-n8n-pull-fixture', calls)

    def test_failed_pull_preserves_workload_and_removes_probe(self):
        self.assertEqual(self.run_role(fail=True), [])
        calls = [json.loads(line) for line in (self.root / 'calls.jsonl').read_text().splitlines()]
        self.assertTrue(any('delete' in call and 'eva-n8n-pull-fixture' in call for call in calls))
        self.assertFalse(any(call[0] == 'apply' and call[-1] != '-' for call in calls))


class N8nPreparationTests(unittest.TestCase):
    def test_qdrant_publishing_reuses_exact_external_docker_credential_and_protocol(self):
        with tempfile.TemporaryDirectory(prefix='eva-external-artifacts-') as temp:
            root = Path(temp)
            cache = root / 'cache'
            docker = root / 'docker'
            docker.mkdir()
            config = {'auths': {REGISTRY: {'auth': base64.b64encode(('publisher:' + PASSWORD).encode()).decode()},
                                'other.test': {'auth': 'do-not-copy'}}}
            (docker / 'config.json').write_text(json.dumps(config))
            before = (docker / 'config.json').read_bytes()
            values = cache / 'eva-agent/release/test-release/eva-agent-qdrant/values-k3s.harbor.yaml'
            values.parent.mkdir(parents=True)
            values.write_text('env:\n  - name: SNAPSHOT_SPECS\n    value: |\n      test|snapshot.bin|collection\n')
            snapshots = cache / 'qdrant-snapshots'
            snapshots.mkdir()
            (snapshots / 'snapshot.bin').write_text('fixture')
            oras = root / 'oras'
            oras.write_text('#!' + sys.executable + '\n' + r'''
import json, os, pathlib, sys
args = sys.argv[1:]
assert args[0] != 'login', 'Existing credentials must be reused'
assert '--plain-http' not in args, 'Configured HTTPS must be preserved'
config = json.loads(pathlib.Path(args[args.index('--registry-config') + 1]).read_text())
assert set(config['auths']) == {'harbor.test:32080'}, 'Unrelated credentials leaked'
with pathlib.Path(os.environ['ARTIFACT_CALLS']).open('a') as stream:
    stream.write(json.dumps(args) + '\n')
sys.exit(1 if args[0] == 'manifest' else 0)
''')
            oras.chmod(0o755)
            env = {key: value for key, value in os.environ.items()
                   if not key.startswith(('REPOSITORY_', 'HARBOR_', 'EVA_AGENT_'))}
            env.update({'EVA_CACHE_ROOT': str(cache), 'EVA_AGENT_RELEASE': 'test-release',
                        'REPOSITORY_REGISTRY': REGISTRY, 'REPOSITORY_PROJECT': 'eva',
                        'REPOSITORY_USE_DOCKER_AUTH': 'true', 'REPOSITORY_PLAIN_HTTP': 'false',
                        'DOCKER_CONFIG': str(docker), 'ORAS_CMD': str(oras), 'ARTIFACT_CALLS': str(root / 'calls'),
                        'LOCAL_HARBOR_YML': str(root / 'stale.yml')})
            (root / 'stale.yml').write_text('hostname: harbor.test\nharbor_admin_password: stale-password\n')
            result = subprocess.run(['bash', str(ROOT / 'scripts/publish/push_qdrant_snapshots_to_harbor.sh')], env=env,
                                    text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertNotIn(PASSWORD, result.stdout)
            self.assertEqual(before, (docker / 'config.json').read_bytes())
            self.assertIn(REGISTRY + '/eva/qdrant-snapshots:test', (snapshots / 'harbor-artifacts.txt').read_text())

    def test_n8n_only_download_and_publish_need_no_chart(self):
        with tempfile.TemporaryDirectory(prefix='eva-n8n-images-') as temp:
            root = Path(temp)
            binary = root / 'bin'
            binary.mkdir()
            tool = binary / 'docker'
            tool.write_text('#!/bin/sh\ncase "$1" in\nimage) if [ "$#" -gt 3 ]; then echo amd64/linux; '
                            'else echo \'[{"Os":"linux","Architecture":"amd64"}]\'; fi ;;\nlogin) cat >/dev/null ;;\nesac\n')
            tool.chmod(0o755)
            helm = binary / 'helm'
            helm.write_text('#!/bin/sh\necho "n8n should not render a Helm chart" >&2\nexit 1\n')
            helm.chmod(0o755)
            environment = os.environ.copy()
            # Use a different catalogue pin to prove the script does not hardcode a tag.
            catalog = root / 'version.yaml'
            catalog.write_text((ROOT / 'src/solution/version.yaml').read_text().replace('n8n:2.32.7', 'n8n:2.32.8'))
            environment.update({'PATH': str(binary) + os.pathsep + environment.get('PATH', ''),
                                'EVA_CACHE_ROOT': str(root / 'cache'), 'COMPONENTS': 'n8n',
                                'EVA_SOLUTION_VERSION_FILE': str(catalog), 'N8N_IMAGE': 'docker.n8n.io/n8nio/n8n:2.32.8',
                                'REPOSITORY_REGISTRY': REGISTRY, 'REPOSITORY_PROJECT': 'eva',
                                'REPOSITORY_AUTO_LOGIN': 'false', 'REPOSITORY_MIRROR_PATH_IMAGES': 'false'})
            result = subprocess.run(['bash', str(ROOT / 'scripts/download/download_eva_images.sh')], env=environment,
                                    text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
            self.assertEqual(result.returncode, 0, result.stdout)
            images = root / 'cache/images'
            self.assertEqual((images / 'images-pulled.txt').read_text(), 'docker.n8n.io/n8nio/n8n:2.32.8\n')
            result = subprocess.run(['bash', str(ROOT / 'scripts/publish/push_images_to_repository.sh')], env=environment,
                                    text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertIn(REGISTRY + '/eva/n8n:2.32.8', (images / 'repository-mapping.txt').read_text())


if __name__ == '__main__':
    unittest.main()

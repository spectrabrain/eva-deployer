"""Pre-start DB copy and legacy-user preservation for App MySQL.

Uses kubectl/MySQL clients and an isolated read-only reader in the existing App image.
Never start/import the application or call the LicenseSpring server. Child diagnostics may contain
credentials or row data: expose only our fixed, actionable error messages.
"""

import argparse
import base64
import csv
import copy
from contextlib import contextmanager
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time
import uuid
from datetime import datetime, timezone

import yaml


class UnsafeTransition(Exception):
    pass


def require(condition, message):
    if not condition:
        raise UnsafeTransition(message)


def identifier(value):
    require(isinstance(value, str) and re.fullmatch(r"[A-Za-z0-9_]+", value),
            "Unsupported SQL identifier; use letters, digits and underscores.")
    return "`" + value + "`"


def private_dir(path):
    path = Path(path)
    require(path.is_absolute(), "Backup root must be an absolute path.")
    for item in [*reversed(path.parents), path]:
        require(not item.is_symlink(), "Backup path contains a symlink.")
    path.mkdir(mode=0o700, parents=True, exist_ok=True)
    require(path.is_dir() and path.stat().st_uid == os.geteuid(),
            "Backup directory must belong to the executing account.")
    path.chmod(0o700)
    return path


def write_json(path, value):
    # Unique run directories: never overwrite a prior successful backup.
    with path.open("x", encoding="utf-8") as stream:
        json.dump(value, stream, indent=2)
        stream.write("\n")
        stream.flush()
        os.fsync(stream.fileno())
    sync_directory(path.parent)


def sync_directory(path):
    descriptor = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)


def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


class Transition:
    def __init__(self, namespace, release, resources, backup_root, source="", auto=True,
                 client_image="mysql:8.0.42-bookworm", required_registry=""):
        self.namespace = namespace
        self.release = release
        self.resources = resources
        self.backup_root = Path(backup_root)
        self.explicit_source = source
        self.auto = auto
        self.pod = None
        self.container = None
        self.directory = None
        self.csv_files = []
        self.identity_updated = False
        self.client_image = client_image
        self.external = False
        self.required_registry = required_registry

    def preflight(self):
        """Reject unsupported connection/storage changes while App is still running."""
        proposed = self.resource("Deployment", self.release)
        desired = self.env(self.app_container(proposed), rendered=True)
        target = desired.get("MYSQL_NAME")
        identifier(target)
        mysql_name = (self.release + "-mysql")[:63].rstrip("-")
        internal = any(r.get("kind") == "Deployment" and r.get("metadata", {}).get("name") == mysql_name
                       for r in self.resources)
        current_mysql = self.get("deployment", mysql_name)
        current_app = self.get("deployment", self.release)
        if not internal:
            require(not current_mysql, "Internal-to-external DB changes require a separate migration before upgrade.")
            require(desired.get("MYSQL_HOST") and desired.get("MYSQL_USER") and "MYSQL_PSWD" in desired,
                    "External DB connection settings are incomplete.")
            require(str(desired.get("MYSQL_PORT", "")).isdigit()
                    and 0 < int(desired["MYSQL_PORT"]) <= 65535, "External DB port is invalid.")
            require(not self.explicit_source or self.explicit_source == target,
                    "External DB source/name changes require a separate migration before upgrade.")
        elif not current_mysql:
            require(not current_app, "Existing/external DB cannot be switched to internal MySQL without a separate migration.")
        else:
            require(current_app is not None, "Existing MySQL without App deployment: specify and validate recovery manually.")
        if current_app is not None:
            current = self.env(self.app_container(current_app))
            require(all(current.get(k) == desired.get(k) for k in ("MYSQL_HOST", "MYSQL_PORT", "MYSQL_USER", "MYSQL_PSWD")),
                    "DB endpoint/credentials change is not a DB-name migration; preserve current connection settings.")
            if not internal:
                require(current.get("MYSQL_NAME") == target,
                        "External DB name changes require a separate migration before upgrade.")
            for mount in ("/apps/backend/app/data", "/apps/backend/app/.license/LicenseSpring"):
                require(self.storage(current_app, self.app_container(current_app), mount)
                        == self.storage(proposed, self.app_container(proposed), mount),
                        "App data/license storage must stay unchanged during DB preparation.")
            if current_mysql is not None:
                require(current.get("MYSQL_USER") == "root", "Automatic internal DB copy currently requires the existing root App user.")
                old = current_mysql["spec"]["template"]["spec"]["containers"]
                new = self.resource("Deployment", mysql_name)["spec"]["template"]["spec"]["containers"]
                require(len(old) == len(new) == 1, "Ambiguous internal MySQL container.")
                require(self.storage(current_mysql, old[0], "/var/lib/mysql")
                        == self.storage(self.resource("Deployment", mysql_name), new[0], "/var/lib/mysql"),
                        "MySQL storage change requires manual migration; refusing DB copy into different storage.")
        return {"changed": False, "status": "database-preflight-passed", "database_type": "internal" if internal else "external"}

    @contextmanager
    def external_client(self, desired, proposed):
        """A short-lived MySQL client; credentials travel through stdin/Secret refs."""
        require(not self.required_registry or self.client_image.startswith(self.required_registry + "/"),
            "Closed-network DB client must use the selected Harbor; no external-registry fallback allowed.")
        name = "eva-db-backup-" + uuid.uuid4().hex[:16]
        values = {"HOST": desired["MYSQL_HOST"], "PORT": desired["MYSQL_PORT"],
                  "USER": desired["MYSQL_USER"], "PASSWORD": desired["MYSQL_PSWD"]}
        secret = {"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
                  "metadata": {"name": name, "namespace": self.namespace}, "stringData": values}
        pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "namespace": self.namespace},
               "spec": {"restartPolicy": "Never", "automountServiceAccountToken": False,
                        "activeDeadlineSeconds": 3600, "terminationGracePeriodSeconds": 1,
                        "containers": [{"name": "client", "image": self.client_image,
                                        "command": ["sh", "-c", "sleep 3600"],
                                        "env": [{"name": "EVA_DB_" + key,
                                                 "valueFrom": {"secretKeyRef": {"name": name, "key": key}}}
                                                for key in values],
                                        "securityContext": {"allowPrivilegeEscalation": False,
                                                            "readOnlyRootFilesystem": True,
                                                            "capabilities": {"drop": ["ALL"]}},
                                        "resources": {"requests": {"cpu": "100m", "memory": "128Mi"},
                                                      "limits": {"cpu": "1", "memory": "512Mi"}}}]}}
        source = proposed["spec"]["template"]["spec"]
        if source.get("imagePullSecrets"):
            pod["spec"]["imagePullSecrets"] = copy.deepcopy(source["imagePullSecrets"])
        created = []
        try:
            for resource in (secret, pod):
                self.run_command(self.kubectl("create", "-f", "-"), input=json.dumps(resource).encode(), stdout=subprocess.PIPE)
                created.append(resource["kind"].lower())
            self.run_command(self.kubectl("wait", "--for=condition=Ready", "pod/" + name, "--timeout=120s"), stdout=subprocess.PIPE)
            self.external = True
            self.pod, self.container = name, "client"
            yield
        finally:
            self.external = False
            cleanup_failed = False
            for kind in reversed(created):
                try:
                    self.run_command(self.kubectl("delete", kind, name, "--ignore-not-found=true", "--wait=true", "--timeout=60s"), stdout=subprocess.PIPE)
                except UnsafeTransition:
                    cleanup_failed = True
            require(not cleanup_failed, "External DB client cleanup failed; remove temporary eva-db-backup resources before retry.")

    def run_external(self, current_app, desired, proposed):
        self.preflight()
        target = desired["MYSQL_NAME"]
        if current_app is not None:
            require(current_app["spec"].get("replicas", 1) == 0,
                    "App Deployment must be scaled to zero before DB preparation.")
            pods = json.loads(self.run_command(self.kubectl("get", "pods", "-l",
                        "app.kubernetes.io/instance=" + self.release + ",component=eva-app", "-o", "json"),
                        stdout=subprocess.PIPE).stdout)["items"]
            require(not pods, "App Pods must be fully terminated before external DB backup.")
        with self.external_client(desired, proposed):
            # SELECT-only validation and transaction dump need no global PROCESS
            # or performance_schema permissions on a managed external database.
            require(self.sql("SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME='" + target + "';") == "1",
                    "External database must exist and be accessible to the configured App user.")
            tables = self.tables(target)
            if not tables and current_app is None:
                return {"changed": False, "status": "new-install-empty-external-database", "copied": False}
            require({"config", "alembic_version"}.issubset(tables),
                    "Existing external database is not an identifiable EVA App DB; refusing a silent fresh identity.")
            self.backup_root = private_dir(self.backup_root)
            with (self.backup_root / ".lock").open("a") as lock:
                try:
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError as exc:
                    raise UnsafeTransition("Another App DB preparation is running.") from exc
                before = self.snapshot(target)
                self.export_legacy_users(target)
                directory = self.backup_directory()
                dump = directory / (target + ".sql")
                self.dump(target, dump)
                require(self.snapshot(target) == before,
                        "External DB changed during backup; stop other writers and retry before upgrading.")
                write_json(directory / "external-backup.json", {"database": target, "snapshot": before,
                           "dump_sha256": sha256(dump), "verified": True, "scope": "read-only-backup"})
                result = {"changed": True, "status": "external-database-backed-up", "copied": False,
                          "source": target, "destination": target, "source_retained": True,
                          "identity_updated": False, "license_identity": "existing-external-retained",
                          "backup_directory": str(directory), "legacy_user_csv": self.csv_files}
                write_json(directory / "result.json", result)
                return result

    def cached_license(self, current_app, desired):
        """Use the existing image and storage, not App startup or network APIs."""
        current = self.env(self.app_container(current_app))
        product = desired.get("LICENSE_PRODUCT_CODE")
        require(product and current.get("LICENSE_PRODUCT_CODE") == product,
                "License product change requires manual review before DB preparation.")
        container = self.app_container(current_app)
        require(not self.required_registry or container["image"].startswith(self.required_registry + "/"),
            "Closed-network license reader must use the verified selected-Harbor image; no external-registry fallback allowed.")
        spec = current_app["spec"]["template"]["spec"]
        mounts = [copy.deepcopy(m) for m in container["volumeMounts"]
                  if m["mountPath"] == "/apps/backend/app/.license/LicenseSpring"]
        require(len(mounts) == 1 and not mounts[0].get("subPathExpr"),
                "License mount is ambiguous or uses unsupported subPathExpr.")
        mount = mounts[0]
        mount.update(mountPath="/eva-license", readOnly=True)
        volume = copy.deepcopy(next(v for v in spec["volumes"] if v["name"] == mount["name"]))
        if "persistentVolumeClaim" in volume:
            volume["persistentVolumeClaim"]["readOnly"] = True
        elif "hostPath" in volume:
            volume["hostPath"]["type"] = "Directory"  # Never create a missing cache directory.
        else:
            raise UnsafeTransition("Unsupported license storage.")
        db_pod = self.get("pod", self.pod)
        if db_pod is None or not db_pod.get("spec", {}).get("nodeName"):
            raise UnsafeTransition("Cannot place license reader on the verified MySQL node.")
        if "hostPath" in volume:
            # hostPath contents are node-local. Do not accidentally treat a
            # different node's empty path as 'no license' on multi-node sites.
            nodes = json.loads(self.run_command(["kubectl", "--request-timeout=30s", "get", "nodes", "-o", "json"],
                            stdout=subprocess.PIPE).stdout)["items"]
            require(len(nodes) == 1 and nodes[0]["metadata"]["name"] == db_pod["spec"]["nodeName"],
                "Automatic hostPath license reading requires a single verified node; use manual review on multi-node clusters.")
        name = "eva-license-reader-" + uuid.uuid4().hex[:16]
        labels = {"eva-deployer-license-reader": name}
        policy = {"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
                  "metadata": {"name": name, "namespace": self.namespace},
                  "spec": {"podSelector": {"matchLabels": labels},
                           "policyTypes": ["Ingress", "Egress"], "ingress": [], "egress": []}}
        environment = [{"name": "LICENSE_PRODUCT_CODE", "value": product}]
        for key in ("LICENSE_FILE_KEY", "LICENSE_FILE_IV"):
            # Preserve current image's decryption settings, and refuse a secret
            # rotation disguised as identity repair.
            require(desired.get(key) == current.get(key), "License file encryption settings changed; manual review required.")
            if key in current:
                environment.append({"name": key, "value": current[key]})
        security = {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                    "capabilities": {"drop": ["ALL"]}}
        pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {
            "name": name, "namespace": self.namespace, "labels": labels}, "spec": {
                "nodeName": db_pod["spec"]["nodeName"], "restartPolicy": "Never",
                "activeDeadlineSeconds": 180, "terminationGracePeriodSeconds": 1,
                "automountServiceAccountToken": False,
                "containers": [{"name": "reader", "image": container["image"],
                                "imagePullPolicy": "IfNotPresent", "command": ["/bin/sh", "-c", "sleep 180"],
                                "env": environment, "volumeMounts": [mount], "securityContext": security,
                                "resources": {"requests": {"cpu": "10m", "memory": "64Mi"},
                                              "limits": {"cpu": "500m", "memory": "256Mi"}}}],
                "volumes": [volume]}}
        for key in ("imagePullSecrets", "tolerations"):
            if key in spec:
                pod["spec"][key] = copy.deepcopy(spec[key])
        source = Path(__file__).with_name("read_license_identity.py").read_bytes()
        # Unique names: create (not apply/adopt), clean up only resources created here.
        created = []
        try:
            for resource in (policy, pod):
                self.run_command(self.kubectl("create", "-f", "-"), input=json.dumps(resource).encode(), stdout=subprocess.PIPE)
                created.append(resource["kind"].lower())
            try:
                self.run_command(self.kubectl("wait", "--for=condition=Ready", "pod/" + name, "--timeout=120s"), stdout=subprocess.PIPE)
            except UnsafeTransition as exc:
                raise UnsafeTransition("License reader Pod did not become ready; verify the preserved App image and its selected-registry pull access. No identity correction allowed.") from exc
            try:
                raw = self.run_command(self.kubectl("exec", "-i", name, "-c", "reader", "--",
                                                    "python", "-B", "-"), input=source, stdout=subprocess.PIPE).stdout
            except UnsafeTransition as exc:
                raise UnsafeTransition("Local license identity read failed; verify cache integrity, product and image encryption settings. No identity correction allowed.") from exc
            result = json.loads(raw)
            require(isinstance(result, dict) and result.get("status") in ("present", "absent") and result.get("product") == product,
                    "Invalid local license identity response.")
            return result
        finally:
            cleanup_failed = False
            for kind in reversed(created):
                try:
                    self.run_command(self.kubectl("delete", kind, name, "--ignore-not-found=true", "--wait=true", "--timeout=60s"),
                                     stdout=subprocess.PIPE)
                except UnsafeTransition:
                    cleanup_failed = True
            require(not cleanup_failed, "License reader cleanup failed; remove temporary eva-license-reader resources before retry.")

    def align_license_identity(self, target, evidence):
        if evidence["status"] == "absent":
            return "no-local-license"
        identity = evidence.get("eva_id_hex", "")
        require(bool(re.fullmatch(r"(?:[0-9A-F]{2}){1,128}", identity)), "Invalid cached EVA identity.")
        old = self.eva_id(target)
        if old == identity:
            return "matched"
        self.require_quiescent_databases(target)
        require(self.sql("SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA='"
                         + target + "' AND EVENT_OBJECT_TABLE='config';") == "0",
                "Config triggers prevent an identity-only correction.")
        require(self.sql("SELECT COUNT(*) FROM information_schema.KEY_COLUMN_USAGE WHERE REFERENCED_TABLE_SCHEMA='"
                 + target + "' AND REFERENCED_TABLE_NAME='config' AND REFERENCED_COLUMN_NAME='value';") == "0",
            "Foreign key references to config.value prevent an identity-only correction.")
        require(self.sql("SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA='"
                         + target + "' AND TABLE_NAME='config';") == "InnoDB",
                "Identity-only correction requires InnoDB config storage.")
        directory = self.backup_directory()
        dump = directory / (target + "-before-identity.sql")
        self.dump(target, dump)
        encrypted = base64.b64decode(evidence["encrypted_cache_base64"], validate=True)
        require(hashlib.sha256(encrypted).hexdigest() == evidence["cache_sha256"], "License cache checksum mismatch.")
        with (directory / "license-cache-before-identity.key").open("xb") as stream:
            stream.write(encrypted)
            stream.flush()
            os.fsync(stream.fileno())
        before = self.snapshot(target)
        write_json(directory / "identity-before.json", {
            "database": target, "old_eva_id_hex": old, "license_eva_id_hex": identity,
            "license_product": evidence["product"], "license_cache_sha256": evidence["cache_sha256"],
            "database_dump_sha256": sha256(dump), "scope": "config.eva_id-only", "snapshot": before})
        # The only DML in this feature; CAS avoids overwriting a concurrently
        # changed identity. No generated ID, INSERT, DROP, other rows or source writes.
        self.require_quiescent_databases(target)
        count = self.sql("START TRANSACTION; UPDATE " + identifier(target)
                         + ".config SET value=CONVERT(0x" + identity + " USING utf8mb4) "
                         + "WHERE `key`='eva_id' AND HEX(value)='" + old + "'; SELECT ROW_COUNT(); COMMIT;")
        require(count == "1", "Identity changed concurrently; correction refused, review private backup.")
        expected = dict(before, eva_id=identity)
        require(self.snapshot(target) == expected,
                "Identity correction verification failed; review private backup before retry.")
        self.identity_updated = True
        write_json(directory / "identity-complete.json", {"database": target, "scope": "config.eva_id-only", "verified": True})
        return "corrected"

    def run_command(self, args, **kwargs):
        try:
            result = subprocess.run(args, stderr=subprocess.PIPE, timeout=3600,
                                    check=False, **kwargs)
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise UnsafeTransition("DB preparation command unavailable or timed out; inspect private backups.") from exc
        require(result.returncode == 0,
                "DB preparation command failed; check Kubernetes/MySQL access and private backups. Child output suppressed.")
        return result

    def kubectl(self, *args):
        return ["kubectl", "-n", self.namespace, "--request-timeout=30s", *args]

    def get(self, kind, name):
        raw = self.run_command(self.kubectl("get", kind, name, "--ignore-not-found=true", "-o", "json"),
                               stdout=subprocess.PIPE).stdout
        return json.loads(raw) if raw.strip() else None

    def resource(self, kind, name):
        matches = [r for r in self.resources if r.get("kind") == kind
                   and r.get("metadata", {}).get("name") == name
                   and r.get("metadata", {}).get("namespace", self.namespace) == self.namespace]
        require(len(matches) == 1, "Rendered Chart resource identity is ambiguous or unsupported.")
        return matches[0]

    def env(self, container, rendered=False):
        values = {}

        def config(kind, name):
            obj = self.resource(kind, name) if rendered else self.get(kind.lower(), name)
            if obj is None:
                raise UnsafeTransition("Referenced DB environment resource is missing.")
            data = dict(obj.get("data", {}))
            if kind == "Secret":
                data = {k: base64.b64decode(v, validate=True).decode("utf-8") for k, v in data.items()}
                data.update(obj.get("stringData", {}))
            return data

        for ref in container.get("envFrom", []):
            require(not ref.get("prefix"), "Prefixed App environment is unsupported for automatic DB preparation.")
            for key, kind in (("configMapRef", "ConfigMap"), ("secretRef", "Secret")):
                if key in ref:
                    values.update(config(kind, ref[key]["name"]))
        for item in container.get("env", []):
            if "value" in item:
                values[item["name"]] = str(item["value"])
            elif "valueFrom" in item:
                for key, kind in (("configMapKeyRef", "ConfigMap"), ("secretKeyRef", "Secret")):
                    if key in item["valueFrom"]:
                        ref = item["valueFrom"][key]
                        values[item["name"]] = config(kind, ref["name"])[ref["key"]]
        return values

    @staticmethod
    def app_container(deployment):
        containers = deployment["spec"]["template"]["spec"]["containers"]
        matches = [c for c in containers if c.get("name") == "eva-app"]
        require(len(matches) == 1, "Automatic DB preparation requires exactly one eva-app container.")
        return matches[0]

    @staticmethod
    def storage(deployment, container, mount_path):
        spec = deployment["spec"]["template"]["spec"]
        mounts = [m for m in container.get("volumeMounts", []) if m.get("mountPath") == mount_path]
        require(len(mounts) == 1, "Required persistent DB/license mount is missing or ambiguous.")
        mount = mounts[0]
        volumes = [v for v in spec.get("volumes", []) if v["name"] == mount["name"]]
        require(len(volumes) == 1, "Persistent volume is missing or ambiguous.")
        volume = volumes[0]
        if "hostPath" in volume:
            backing = ("hostPath", "/" + os.path.normpath(volume["hostPath"]["path"]).lstrip("/"))
        elif "persistentVolumeClaim" in volume:
            backing = ("pvc", volume["persistentVolumeClaim"]["claimName"])
        else:
            raise UnsafeTransition("Automatic DB preparation supports only persistent hostPath/PVC storage.")
        return backing + (mount.get("subPath", ""), mount.get("subPathExpr", ""))

    def mysql(self, args, **kwargs):
        # Password remains inside the DB container; never pass it via argv,
        # controller env, shell history, or backup metadata.
        if self.external:
            shell = ('export MYSQL_PWD="$EVA_DB_PASSWORD"; client="$1"; shift; '
                     'exec "$client" --host="$EVA_DB_HOST" --port="$EVA_DB_PORT" '
                     '--user="$EVA_DB_USER" "$@"')
            args = [arg for arg in args if arg != "--user=root"]
            return self.run_command(self.kubectl("exec", "-i", self.pod, "-c", self.container,
                                                "--", "sh", "-c", shell, "sh", *args), **kwargs)
        shell = ('test -n "$MYSQL_ROOT_PASSWORD" || exit 40; '
                 'export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"; exec "$@"')
        return self.run_command(self.kubectl("exec", "-i", self.pod, "-c", self.container,
                                            "--", "sh", "-c", shell, "sh", *args), **kwargs)

    def sql(self, statement):
        return self.mysql(["mysql", "--user=root", "--default-character-set=utf8mb4",
                           "--batch", "--raw", "--skip-column-names"],
                          input=statement.encode("utf-8"), stdout=subprocess.PIPE).stdout.decode("utf-8").rstrip("\n")

    def require_quiescent_databases(self, *databases):
        for db in databases:
            identifier(db)
        names = ",".join("'" + db + "'" for db in sorted(set(databases)))
        # A sleeping JDBC/DBeaver connection alone is not a writer. A sleeping
        # transaction or LOCK TABLES session is still unsafe. Inspect metadata,
        # never SQL text, and never KILL a viewer's connection. Locks also catch
        # schema-qualified access from a connection using a different default DB.
        scope = "(p.DB IN (" + names + ") OR p.DB IS NULL)"
        statement = (
            "SELECT @@performance_schema,"
            "(SELECT COUNT(*) FROM performance_schema.setup_instruments "
            "WHERE NAME='wait/lock/metadata/sql/mdl' AND ENABLED='YES'),"
            "(SELECT COUNT(*) FROM information_schema.PROCESSLIST p "
            # MySQL's idle event_scheduler is a schema-less Daemon, not a client
            # query. Executing event workers still have Query/transaction/locks.
            "WHERE p.ID!=CONNECTION_ID() AND " + scope + " AND p.COMMAND NOT IN ('Sleep','Daemon')),"
            "(SELECT COUNT(*) FROM information_schema.INNODB_TRX t "
            "JOIN information_schema.PROCESSLIST p ON p.ID=t.trx_mysql_thread_id "
            "WHERE p.ID!=CONNECTION_ID() AND " + scope + "),"
            "(SELECT COUNT(*) FROM performance_schema.metadata_locks m "
            "JOIN performance_schema.threads th ON th.THREAD_ID=m.OWNER_THREAD_ID "
            "WHERE th.PROCESSLIST_ID!=CONNECTION_ID() AND m.OBJECT_SCHEMA IN (" + names + "));"
        )
        # Brief metadata refreshes in a DB viewer must not fail an installation.
        # This is a bounded wait, not permission to edit data during maintenance.
        for attempt in range(6):
            cells = self.sql(statement).split("\t")
            require(len(cells) == 5 and all(re.fullmatch(r"[0-9]+", cell) for cell in cells),
                    "Cannot verify DB session safety; session metadata response is invalid.")
            enabled, instrumented, active, transactions, locks = map(int, cells)
            require(enabled == instrumented == 1,
                    "Cannot verify DB session safety; MySQL performance_schema and metadata lock instrumentation must be enabled.")
            if active == transactions == locks == 0:
                return
            if attempt < 5:
                time.sleep(1)
            else:
                raise UnsafeTransition(
                    "Other DB sessions are busy or hold transactions/locks "
                    "(active=" + str(active) + ", transactions=" + str(transactions) + ", locks=" + str(locks) + "); "
                    "finish queries and commit/rollback or release locks before retry. "
                    "Idle transaction-free DB viewer connections are allowed."
                )

    def tables(self, db):
        identifier(db)
        text = self.sql("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA='"
                        + db + "' ORDER BY TABLE_NAME;")
        return text.splitlines() if text else []

    def eva_id(self, db):
        value = self.sql("SELECT HEX(value) FROM " + identifier(db) + ".config WHERE `key`='eva_id';")
        require(bool(re.fullmatch(r"[0-9A-Fa-f]+", value)) and len(value) % 2 == 0,
                "Source/destination config.eva_id is missing or ambiguous; no identity will be generated.")
        return value

    def backup_directory(self):
        if self.directory is None:
            self.directory = Path(tempfile.mkdtemp(
                prefix=datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ-"), dir=self.backup_root))
            self.directory.chmod(0o700)
            sync_directory(self.backup_root)
        return self.directory

    def require_verified_copy(self, target):
        # A failed restore can already contain config/alembic_version. Do not
        # mistake that partial DB for a pre-existing, healthy destination on retry.
        receipts = sorted(self.backup_root.glob("*/source.json"),
                          key=lambda path: (path.stat().st_mtime_ns, str(path)), reverse=True)
        for path in receipts:
            require(not path.is_symlink() and not path.parent.is_symlink(), "Copy receipt path contains a symlink.")
            receipt = json.loads(path.read_text())
            if receipt.get("destination") != target:
                continue
            complete = path.with_name("copy-complete.json")
            require(complete.is_file() and not complete.is_symlink(),
                    "Previous DB copy is incomplete; review private backup and destination before retry.")
            result = json.loads(complete.read_text())
            require(result.get("verified") is True and result.get("destination") == target
                    and result.get("source") == receipt.get("source"),
                    "Previous DB copy is incomplete or unverified; manual review required.")
            break

    def dump(self, db, path):
        with path.open("xb") as stream:
            self.mysql(["mysqldump", "--user=root", "--default-character-set=utf8mb4",
                        "--single-transaction", "--quick", "--hex-blob", "--no-tablespaces",
                        "--set-gtid-purged=OFF", "--skip-comments", "--skip-dump-date",
                        "--order-by-primary", "--skip-add-locks", "--triggers", db], stdout=stream)
            stream.flush()
            os.fsync(stream.fileno())
        require(path.stat().st_size > 0, "Empty DB dump; migration stopped.")

    def snapshot(self, db):
        # Quiesced App + InnoDB transaction dump. Never trust estimated TABLE_ROWS.
        tables = self.tables(db)
        counts = {t: self.sql("SELECT COUNT(*) FROM " + identifier(db) + "." + identifier(t) + ";")
                  for t in tables}
        revisions = self.sql("SELECT version_num FROM " + identifier(db) + ".alembic_version ORDER BY version_num;")
        return {"tables": counts, "eva_id": self.eva_id(db), "alembic": revisions}

    def validate_copy_triggers(self, source, source_tables):
        # HEX keeps multiline bodies and mysql batch separators unambiguous.
        # Never print definitions: an unknown trigger may contain private literals.
        raw = self.sql("SELECT HEX(TRIGGER_NAME),HEX(EVENT_MANIPULATION),HEX(EVENT_OBJECT_TABLE),"
                       "HEX(ACTION_TIMING),HEX(ACTION_ORIENTATION),HEX(ACTION_STATEMENT) "
                       "FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA='" + source
                       + "' ORDER BY TRIGGER_NAME;")
        if not raw:
            return
        message = ("Source DB " + source + " has an unsupported trigger; only the verified local fewshot "
                   "delete trigger can be copied automatically. Manual migration required.")
        rows = raw.splitlines()
        require(len(rows) == 1 and {"fewshot", "deleted_frame"}.issubset(source_tables), message)
        cells = rows[0].split("\t")
        require(len(cells) == 6 and all(re.fullmatch(r"(?:[0-9A-Fa-f]{2})+", cell) for cell in cells), message)
        try:
            name, event, table, timing, orientation, body = [bytes.fromhex(cell).decode("utf-8") for cell in cells]
        except UnicodeDecodeError as exc:
            raise UnsafeTransition(message) from exc
        require((name, event, table, timing, orientation)
                == ("trg_after_delete_fewshot", "DELETE", "fewshot", "AFTER", "ROW"), message)
        # An intentionally narrow grammar, not a SQL rewriter: allow only this
        # product trigger's schema-local INSERT with OLD.frame_path and NOW().
        # Identifiers stay case-sensitive; quoted identifiers/keyword case and
        # whitespace are harmless. Qualified DB names, comments, BEGIN blocks,
        # literals, extra statements and every other trigger remain unsupported.
        frame = r"(?:frame_path|`frame_path`)"
        body_pattern = (r"\s*(?i:INSERT\s+INTO)\s+(?:deleted_frame|`deleted_frame`)\s*\(\s*"
                        + frame + r"\s*,\s*(?:created_at|`created_at`)\s*\)\s*"
                        + r"(?i:VALUES)\s*\(\s*(?i:OLD)\s*\.\s*" + frame
                        + r"\s*,\s*(?i:NOW)\s*\(\s*\)\s*\)\s*;?\s*")
        require(re.fullmatch(body_pattern, body) is not None, message)

    def copy_database(self, source, target):
        source_tables = self.tables(source)
        require("config" in source_tables and "alembic_version" in source_tables,
                "Source is not an identifiable EVA App DB; migration stopped.")
        self.eva_id(source)
        require(self.auto, "DB name change requires migration; enable eva_app_db_auto_migrate or migrate manually.")
        require(not self.tables(target),
                "Destination DB is populated: refusing overwrite. Back up and reconcile both DBs manually; source retained.")
        objects = self.sql(
            "SELECT (SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA='" + source
            + "' AND (TABLE_TYPE!='BASE TABLE' OR ENGINE!='InnoDB'))"
            + "+(SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA='" + source + "')"
            + "+(SELECT COUNT(*) FROM information_schema.EVENTS WHERE EVENT_SCHEMA='" + source + "')"
            + "+(SELECT COUNT(*) FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA='" + source
            + "' AND REFERENCED_TABLE_SCHEMA IS NOT NULL AND REFERENCED_TABLE_SCHEMA!='" + source + "');")
        require(objects == "0", "Source DB " + source + " has non-InnoDB tables, stored objects or cross-DB references; manual migration required.")
        self.validate_copy_triggers(source, source_tables)
        self.require_quiescent_databases(source, target)
        before = self.snapshot(source)
        directory = self.backup_directory()
        dump = directory / (source + ".sql")
        self.dump(source, dump)
        write_json(directory / "source.json", {"source": source, "destination": target,
                                               "snapshot": before, "dump_sha256": sha256(dump)})
        charset = self.sql("SELECT DEFAULT_CHARACTER_SET_NAME,DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME='"
                           + source + "';").split("\t")
        require(len(charset) == 2, "Cannot determine source DB charset/collation.")
        self.require_quiescent_databases(source, target)
        self.sql("CREATE DATABASE IF NOT EXISTS " + identifier(target) + " CHARACTER SET "
                 + identifier(charset[0]) + " COLLATE " + identifier(charset[1]) + ";")
        # A failed restore is NOT cleaned up automatically. Retain dump and partial
        # destination; a retry fails closed instead of destroying either DB.
        with dump.open("rb") as stream:
            self.mysql(["mysql", "--user=root", "--default-character-set=utf8mb4", target],
                       stdin=stream, stdout=subprocess.DEVNULL)
        require(self.snapshot(source) == before and self.snapshot(target) == before,
                "Restored DB verification failed (tables/counts/Alembic/eva_id); source retained, inspect private backup.")
        # Compare canonical dumps too: row counts alone cannot prove row fidelity.
        verify = directory / (target + "-verified.sql")
        self.dump(target, verify)
        require(sha256(dump) == sha256(verify),
                "Restored DB content dump differs; source retained, manual review required.")
        write_json(directory / "copy-complete.json", {"source": source, "destination": target,
                                                      "verified": True, "source_retained": True})

    def uninitialized_internal_database(self, current_app, desired, live, target):
        """An existing Deployment is not evidence that App ever initialized MySQL.

        Leave initialization to App on retry. Do not copy/create/drop a DB or
        synthesize an identity. Any prior data/identity/recovery evidence still
        requires the existing preservation path or manual recovery.
        """
        require(not self.explicit_source and live == target,
            "Selected existing DB is missing/empty during a DB-name migration or explicit recovery; review the source DB.")
        for path in [*reversed(self.backup_root.parents), self.backup_root]:
            require(not path.is_symlink(), "Backup path contains a symlink.")
        require(not self.backup_root.exists()
            or (self.backup_root.is_dir() and not any(self.backup_root.iterdir())),
            "DB is missing/empty but prior DB backup/recovery evidence exists; restore or review it before retry.")
        # This is the verified, dedicated internal MySQL with root access.
        # Looking only at the selected DB would miss a legacy/custom database,
        # partial schema, views, or stored routines/events left by an old install.
        system = "('mysql','information_schema','performance_schema','sys')"
        objects = (
            "SELECT (SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA NOT IN " + system + ")"
            "+(SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA NOT IN " + system + ")"
            "+(SELECT COUNT(*) FROM information_schema.EVENTS WHERE EVENT_SCHEMA NOT IN " + system + ");"
        )
        require(self.sql(objects) == "0",
            "DB is missing/empty but internal MySQL contains existing schema objects; review existing data before retry.")
        self.require_quiescent_databases(live, target)
        evidence = self.cached_license(current_app, desired)
        require(evidence.get("status") == "absent",
            "DB is missing/empty but an existing license identity is present or unknown; restore/review the DB before retry.")
        # License inspection may take time. Recheck before permitting App startup.
        self.require_quiescent_databases(live, target)
        require(self.sql(objects) == "0", "Internal DB changed during first-install validation; retry after stopping other writers.")
        return {"changed": False, "status": "new-install-uninitialized-internal-database", "copied": False}

    def run(self):
        self.identity_updated = False
        self.directory = None
        self.csv_files = []
        proposed = self.resource("Deployment", self.release)
        desired = self.env(self.app_container(proposed), rendered=True)
        target = desired.get("MYSQL_NAME")
        if not isinstance(target, str):
            raise UnsafeTransition("Unsupported SQL identifier; use letters, digits and underscores.")
        identifier(target)
        mysql_name = (self.release + "-mysql")[:63].rstrip("-")
        current_mysql = self.get("deployment", mysql_name)
        current_app = self.get("deployment", self.release)
        if not current_mysql:
            internal_target = any(r.get("kind") == "Deployment" and r.get("metadata", {}).get("name") == mysql_name
                                  for r in self.resources)
            if not internal_target:
                return self.run_external(current_app, desired, proposed)
            require(not current_app, "Existing/external DB cannot be switched to internal MySQL without a separate migration.")
            return {"changed": False, "status": "new-install-no-existing-mysql"}
        self.preflight()
        if current_app is None:
            raise UnsafeTransition("Existing MySQL without App deployment: specify and validate recovery manually.")
        require(current_app["spec"].get("replicas", 1) == 0,
            "App Deployment must be scaled to zero before DB preparation.")
        mysql_target = self.resource("Deployment", mysql_name)
        current_env = self.env(self.app_container(current_app))
        require(all(current_env.get(k) == desired.get(k) for k in ("MYSQL_HOST", "MYSQL_PORT", "MYSQL_USER", "MYSQL_PSWD")),
                "DB endpoint/credentials change is not a DB-name migration; preserve current connection settings.")
        require(current_env.get("MYSQL_USER") == "root", "Automatic internal DB copy currently requires the existing root App user.")
        old_mysql_containers = current_mysql["spec"]["template"]["spec"]["containers"]
        new_mysql_containers = mysql_target["spec"]["template"]["spec"]["containers"]
        require(len(old_mysql_containers) == len(new_mysql_containers) == 1, "Ambiguous internal MySQL container.")
        require(self.storage(current_mysql, old_mysql_containers[0], "/var/lib/mysql")
                == self.storage(mysql_target, new_mysql_containers[0], "/var/lib/mysql"),
                "MySQL storage change requires manual migration; refusing DB copy into different storage.")
        for mount in ("/apps/backend/app/data", "/apps/backend/app/.license/LicenseSpring"):
            require(self.storage(current_app, self.app_container(current_app), mount)
                    == self.storage(proposed, self.app_container(proposed), mount),
                    "App data/license storage must stay unchanged during DB preparation.")
        selector = "app.kubernetes.io/instance=" + self.release
        pods_raw = self.run_command(self.kubectl("get", "pods", "-l", selector, "-o", "json"), stdout=subprocess.PIPE).stdout
        pods = json.loads(pods_raw)["items"]
        require(not any(p.get("metadata", {}).get("labels", {}).get("component") == "eva-app" for p in pods),
                "App Pods must be fully terminated before DB backup/copy.")
        db_pods = [p for p in pods if p.get("metadata", {}).get("labels", {}).get("component") == "eva-app-mysql"
                   and not p["metadata"].get("deletionTimestamp")]
        require(len(db_pods) == 1, "Expected exactly one existing internal MySQL Pod.")
        pod = db_pods[0]
        owners = [o for o in pod["metadata"].get("ownerReferences", []) if o.get("controller")]
        require(len(owners) == 1 and owners[0]["kind"] == "ReplicaSet", "MySQL Pod controller cannot be verified.")
        rs = self.get("replicaset", owners[0]["name"])
        require(rs is not None and rs["metadata"]["uid"] == owners[0]["uid"]
                and any(o.get("uid") == current_mysql["metadata"]["uid"] and o.get("controller")
                        for o in rs["metadata"].get("ownerReferences", [])), "MySQL Pod ownership mismatch.")
        self.pod = pod["metadata"]["name"]
        self.container = old_mysql_containers[0]["name"]
        require(any(s.get("name") == self.container and s.get("ready") for s in pod.get("status", {}).get("containerStatuses", [])),
                "MySQL Pod is not ready.")
        pod_containers = [c for c in pod["spec"]["containers"] if c["name"] == self.container]
        require(len(pod_containers) == 1 and self.env(pod_containers[0]).get("MYSQL_ROOT_PASSWORD") == current_env["MYSQL_PSWD"],
                "MySQL Pod credentials cannot be verified; no DB changes made.")
        pod_deployment = {"spec": {"template": {"spec": pod["spec"]}}}
        require(self.storage(pod_deployment, pod_containers[0], "/var/lib/mysql")
            == self.storage(current_mysql, old_mysql_containers[0], "/var/lib/mysql"),
            "Running MySQL Pod and Deployment storage differ; finish the existing rollout first.")
        live = current_env.get("MYSQL_NAME")
        if not isinstance(live, str):
            raise UnsafeTransition("Unsupported SQL identifier; use letters, digits and underscores.")
        identifier(live)
        source = self.explicit_source or live
        identifier(source)
        target_exists = bool(self.tables(target))
        if target_exists:
            # Existing desired DB is authoritative for application DATA. A stale
            # legacy schema is not evidence to replace/merge it, even if IDs differ.
            require(not self.explicit_source or self.explicit_source == target,
                "Destination DB is populated; an explicit different source cannot overwrite it.")
            require({"config", "alembic_version"}.issubset(self.tables(target)),
                "Populated destination is not an identifiable EVA App DB.")
            source = target
        elif not self.explicit_source and target != "eva" and self.tables("eva"):
            if not self.tables(target):
                source = "eva"
        if not self.tables(source):
            return self.uninitialized_internal_database(current_app, desired, live, target)
        self.eva_id(source)
        self.require_quiescent_databases(source, target)
        self.backup_root = private_dir(self.backup_root)
        with (self.backup_root / ".lock").open("a") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError as exc:
                raise UnsafeTransition("Another App DB preparation is running.") from exc
            if target_exists:
                self.require_verified_copy(target)
            evidence = self.cached_license(current_app, desired)
            self.export_legacy_users(source)
            if source != target:
                self.copy_database(source, target)
            elif self.csv_files:
                self.dump(source, self.backup_directory() / (source + ".sql"))
            license_status = self.align_license_identity(target, evidence)
            result = {"changed": bool(self.directory), "source": source, "destination": target,
                      "copied": source != target, "source_retained": True,
                      "existing_destination_retained": target_exists,
                      "license_identity": license_status, "identity_updated": self.identity_updated,
                      "backup_directory": str(self.directory) if self.directory else None,
                      "legacy_user_csv": self.csv_files}
            if self.directory:
                write_json(self.directory / "result.json", result)
            return result

    def export_legacy_users(self, db):
        # Implemented below independently of whether a DB rename is necessary.
        columns = self.sql("SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='"
                           + db + "' AND TABLE_NAME='user' ORDER BY ORDINAL_POSITION;").splitlines()
        if not columns:
            return
        if "user_password" not in columns:
            require("keycloak_user_id" in columns,
                    "Unknown user schema; export/review manually before upgrading.")
            return
        directory = self.backup_directory()
        path = directory / "user_accounts_all.csv"
        # HEX avoids mysql batch escaping and embedded tabs/newlines. N is SQL
        # NULL, H<hex> is a non-NULL string, including an empty string. csv.writer
        # correctly quotes commas, double quotes and embedded line breaks.
        # HEX(integer) encodes its numeric value, not the text shown by SELECT
        # (e.g. HEX(1)='1'). Cast every value to UTF-8 text before hex encoding.
        expressions = ["IF(" + identifier(c) + " IS NULL,'N',CONCAT('H',HEX(CAST(" + identifier(c)
                   + " AS CHAR CHARACTER SET utf8mb4))))" for c in columns]
        raw = self.sql("SELECT " + ",".join(expressions) + " FROM " + identifier(db) + ".`user`;")
        with path.open("x", encoding="utf-8", newline="") as stream:
            writer = csv.writer(stream)
            writer.writerow(columns)
            for line in raw.splitlines():
                cells = line.split("\t")
                require(len(cells) == len(columns), "Legacy CSV row width mismatch; upgrade stopped.")
                row = []
                for cell in cells:
                    require(cell == "N" or re.fullmatch(r"H(?:[0-9A-Fa-f]{2})*", cell),
                            "Legacy CSV cell encoding invalid; upgrade stopped.")
                    row.append("\\N" if cell == "N" else bytes.fromhex(cell[1:]).decode("utf-8"))
                writer.writerow(row)
            stream.flush()
            os.fsync(stream.fileno())
        write_json(directory / "user_accounts_all.metadata.json", {
            "database": db, "columns": columns, "rows": len(raw.splitlines()),
            "sha256": sha256(path), "sql_null": "\\N", "contains_password_hashes": True,
            "purpose": "Private archive; manually re-register approved users in EVA IAM. Not an IAM import file.",
        })
        self.csv_files.append(str(path))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--release", required=True)
    parser.add_argument("--manifest", required=True)
    parser.add_argument("--backup-root", required=True)
    parser.add_argument("--source", default="")
    parser.add_argument("--auto-migrate", choices=("true", "false"), default="true")
    parser.add_argument("--client-image", default="mysql:8.0.42-bookworm")
    parser.add_argument("--required-registry", default="")
    parser.add_argument("--preflight", action="store_true")
    args = parser.parse_args()
    os.umask(0o077)
    try:
        resources = [r for r in yaml.safe_load_all(Path(args.manifest).read_text()) if isinstance(r, dict)]
        transition = Transition(args.namespace, args.release, resources, args.backup_root,
                                args.source, args.auto_migrate == "true", args.client_image, args.required_registry)
        result = transition.preflight() if args.preflight else transition.run()
        print(json.dumps(result))
    except UnsafeTransition as exc:
        print("[ERROR] " + str(exc), file=sys.stderr)
        return 1
    except Exception:
        print("[ERROR] DB preparation failed; review private backup directory and DB schema. Details suppressed to protect credentials/rows.", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())

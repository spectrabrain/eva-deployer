package apply

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"eva-deployer/tools/eva/internal/argocd"
	"eva-deployer/tools/eva/internal/fieldoverride"
	"eva-deployer/tools/eva/internal/operation"
	"eva-deployer/tools/eva/internal/plan"
	"eva-deployer/tools/eva/internal/workspace"
	"gopkg.in/yaml.v3"
)

func TestExecuteRunsPlanAndRecordsResult(t *testing.T) {
	stateRoot := t.TempDir()
	logRoot := t.TempDir()
	workspace := createWorkspace(t)
	releaseRoot := createReleaseSource(t, "")
	runtimeRoot := createRuntime(t)
	record := createOperation(t, stateRoot, workspace, releaseRoot, []plan.Step{{Component: "infra", Playbook: expectedPlaybooks["infra"]}})
	var output bytes.Buffer
	now := fixedClock()

	completed, err := Execute(Options{
		StateRoot: stateRoot, LogRoot: logRoot, RuntimeRoot: runtimeRoot,
		Stdout: &output, Stderr: &output, Now: now,
	}, record)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if completed.Status != operation.Succeeded || completed.ResultPath == "" {
		t.Fatalf("completed operation = %#v", completed)
	}
	if !strings.Contains(output.String(), "EVA_REPO_ROOT="+releaseRoot) {
		t.Fatalf("managed Ansible output = %q", output.String())
	}
	if !strings.Contains(output.String(), "ANSIBLE_COLLECTIONS_PATH="+filepath.Join(runtimeRoot, "collections")) {
		t.Fatalf("managed Ansible collection path = %q", output.String())
	}
	if !strings.Contains(output.String(), "EVA_RUNTIME_ROOT="+runtimeRoot) {
		t.Fatalf("managed Runtime root = %q", output.String())
	}
	if !strings.Contains(output.String(), "ANSIBLE_LOG_PATH="+filepath.Join(completed.LogDirectory, "ansible-internal.log")+"\n") {
		t.Fatalf("operation must retain its private Ansible log: %q", output.String())
	}
	for _, directory := range []string{
		filepath.Join(runtimeRoot, "bin"),
		filepath.Join(runtimeRoot, "venv", "bin"),
	} {
		if !strings.Contains(output.String(), "PATH="+directory) &&
			!strings.Contains(
				output.String(),
				string(os.PathListSeparator)+directory,
			) {
			t.Fatalf(
				"managed Ansible PATH = %q, missing %q",
				output.String(),
				directory,
			)
		}
	}
	for _, path := range []string{completed.ResultPath, filepath.Join(completed.LogDirectory, "ansible.log"), filepath.Join(completed.LogDirectory, "ansible-internal.log")} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("permissions for %s = %o, want 600", path, got)
		}
	}
}

func TestExecuteStopsAfterFailedStep(t *testing.T) {
	stateRoot := t.TempDir()
	workspace := createWorkspace(t)
	releaseRoot := createReleaseSource(t, "fail")
	runtimeRoot := createRuntime(t)
	record := createOperation(t, stateRoot, workspace, releaseRoot, []plan.Step{
		{Component: "infra", Playbook: expectedPlaybooks["infra"]},
		{Component: "app", Playbook: expectedPlaybooks["app"]},
	})
	completed, err := Execute(Options{StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: runtimeRoot, Now: fixedClock()}, record)
	if err == nil || !strings.Contains(err.Error(), "infra") {
		t.Fatalf("Execute() error = %v, want failed infra step", err)
	}
	if completed.Status != operation.Failed {
		t.Fatalf("operation status = %q, want failed", completed.Status)
	}
	contents, err := os.ReadFile(completed.ResultPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(contents), "component:") != 1 {
		t.Fatalf("failed result should contain one step: %s", contents)
	}
}

func TestGPUPreparationFailureBlocksSolutionConfiguration(t *testing.T) {
	stateRoot := t.TempDir()
	record := createOperation(t, stateRoot, createWorkspace(t), createReleaseSource(t, "fail"), []plan.Step{
		{Component: "gpu", Playbook: expectedPlaybooks["gpu"], Targets: []string{"gpu-a"}},
		{Component: "config", Playbook: expectedPlaybooks["config"]},
		{Component: "agent", Playbook: expectedPlaybooks["agent"]},
	})
	var output bytes.Buffer
	completed, err := Execute(Options{StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: createRuntime(t), Stdout: &output, Stderr: &output}, record)
	if err == nil || completed.Status != operation.Failed || !strings.Contains(err.Error(), "gpu") {
		t.Fatalf("GPU preparation failure must stop installation: %v", err)
	}
	contents, err := os.ReadFile(completed.ResultPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(contents), "component:") != 1 || !strings.Contains(output.String(), "--limit gpu-a") {
		t.Fatal("Config/deployment ran after a failed or reboot-pending GPU preparation")
	}
}

func TestExecuteAndRetryPreserveTargetLimits(t *testing.T) {
	stateRoot := t.TempDir()
	record := createOperation(t, stateRoot, createWorkspace(t), createReleaseSource(t, ""), []plan.Step{
		{Component: "iam", Playbook: expectedPlaybooks["iam"], Targets: []string{"iam-a", "iam-b"}},
		{Component: "app", Playbook: expectedPlaybooks["app"], Targets: []string{"app-a"}},
	})
	// Retry copies the persisted Plan, not the current editable config.
	record.Status = operation.Failed
	if err := operation.Update(stateRoot, record); err != nil {
		t.Fatal(err)
	}
	retried, err := operation.Retry(stateRoot, record, fixedClock()())
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, err := Execute(Options{StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: createRuntime(t), Stdout: &output, Stderr: &output}, retried); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "--limit iam-a,iam-b") || !strings.Contains(output.String(), "--limit app-a") {
		t.Fatal("apply/retry lost per-step target limits")
	}
}

func TestExecuteAndRetryPassPreflightReceiptPathsToApp(t *testing.T) {
	for _, connections := range [][]string{{"ssh"}, {"ssh", "ssh"}, {"local"}, {"local", "local"}} {
		t.Run(strings.Join(connections, "-"), func(t *testing.T) {
			workspaceRoot := createWorkspace(t)
			hostDirectory := filepath.Join(workspaceRoot, "inventory", "host_vars")
			if err := os.MkdirAll(hostDirectory, 0o700); err != nil {
				t.Fatal(err)
			}
			stateRoot, receiptRoot := t.TempDir(), t.TempDir()
			var names []string
			expected := map[string]string{}
			for index, connection := range connections {
				name := []string{"mg-d", "mg-e"}[index]
				target := workspace.InstallerTarget{Ansible: map[string]any{
					"ansible_connection": connection, "ansible_host": []string{"192.0.2.10", "192.0.2.11"}[index], "ansible_port": []int{22, 2222}[index],
				}}
				variables, err := yaml.Marshal(target.Ansible)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(hostDirectory, name+".yaml"), variables, 0o600); err != nil {
					t.Fatal(err)
				}
				// This is the existing preflight persistence contract. Installation
				// must reach these receipts without moving them to the site root.
				targetRoot := receiptRoot
				if connection != "local" || len(connections) > 1 {
					targetRoot = argocd.TargetStateRoot(receiptRoot, name, target)
				}
				receipt := argocd.Receipt{SchemaVersion: "v1", SiteID: "customer-a", ClusterName: name, CompletedAt: time.Now(), Applications: []string{name + "-eva-app"},
					RegistrationApplication: "registration", RegistrationRepository: "https://git.example.com/registration.git", RegistrationBranch: "main",
					RegistrationManifest: "clusters/" + name + ".yaml", RegistrationCommit: strings.Repeat("a", 40)}
				if err := argocd.WriteReceipt(targetRoot, receipt); err != nil {
					t.Fatal(err)
				}
				names = append(names, name)
				expected[name] = argocd.ReceiptPath(targetRoot, receipt.SiteID)
			}
			inventory := "[eva]\n" + strings.Join(names, "\n") + "\n"
			if err := os.WriteFile(filepath.Join(workspaceRoot, "inventory", "inventory.ini"), []byte(inventory), 0o600); err != nil {
				t.Fatal(err)
			}
			record := createOperation(t, stateRoot, workspaceRoot, createReleaseSource(t, ""), []plan.Step{{Component: "app", Playbook: expectedPlaybooks["app"], Targets: names}})
			runtimeRoot := createRuntime(t)
			for _, retry := range []bool{false, true} {
				if retry {
					record.Status = operation.Failed
					if err := operation.Update(stateRoot, record); err != nil {
						t.Fatal(err)
					}
					var err error
					record, err = operation.Retry(stateRoot, record, time.Now())
					if err != nil {
						t.Fatal(err)
					}
				}
				var output bytes.Buffer
				completed, err := Execute(Options{StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: runtimeRoot, ArgoCDReceiptRoot: receiptRoot, Stdout: &output, Stderr: &output}, record)
				if err != nil || completed.Status != operation.Succeeded {
					t.Fatalf("app execution retry=%t: %v", retry, err)
				}
				encoded, err := json.Marshal(map[string]any{"eva_argocd_handoff_paths": expected})
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(output.String(), "-e "+string(encoded)) {
					t.Fatalf("app did not receive preflight paths, retry=%t: %s", retry, output.String())
				}
				for _, path := range expected {
					if _, err := os.Stat(path); err != nil {
						t.Fatal("installation moved/deleted a preflight receipt")
					}
				}
				record = completed
			}
		})
	}
}

func TestExecuteRejectsTargetPatterns(t *testing.T) {
	for _, target := range []string{"all", "eva", "node-a:all", "*", "node-a,node-b", "!node-a", "node-a\n"} {
		stateRoot := t.TempDir()
		record := createOperation(t, stateRoot, createWorkspace(t), createReleaseSource(t, ""), []plan.Step{{Component: "app", Playbook: expectedPlaybooks["app"], Targets: []string{target}}})
		if _, err := Execute(Options{StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: createRuntime(t)}, record); err == nil {
			t.Fatalf("unsafe target pattern accepted: %q", target)
		}
	}
}

func TestRunPreconditionRunsOnlyPreconditionWithoutOperationState(t *testing.T) {
	// Explicit preflight must not inherit an uncontrolled log destination.
	inheritedLog := filepath.Join(t.TempDir(), "inherited.log")
	t.Setenv("ANSIBLE_LOG_PATH", inheritedLog)
	workspace := createWorkspace(t)
	releaseRoot := createReleaseSource(t, "")
	runtimeRoot := createRuntime(t)
	var output bytes.Buffer
	root, err := RunPrecondition(Options{RuntimeRoot: runtimeRoot, Stdout: &output, Stderr: &output}, plan.Document{
		SiteID: "customer-a", Workspace: workspace, ReleaseRoot: releaseRoot,
		Steps:            []plan.Step{{Component: "app", Playbook: expectedPlaybooks["app"]}},
		AnsibleExtraVars: []string{"eva_site_id=customer-a"},
		Environment:      map[string]string{"EVA_SITE_ID": "customer-a", "EVA_WORKSPACE_ROOT": workspace},
	})
	if err != nil {
		t.Fatal(err)
	}
	if root != releaseRoot || !strings.Contains(output.String(), expectedPlaybooks["precondition"]) || strings.Contains(output.String(), expectedPlaybooks["app"]) {
		t.Fatalf("RunPrecondition() root=%q output=%q", root, output.String())
	}
	if !strings.Contains(output.String(), "ANSIBLE_LOG_PATH="+os.DevNull+"\n") || strings.Contains(output.String(), inheritedLog) {
		t.Fatalf("preflight must disable file logging with a nonempty path: %q", output.String())
	}
}

func TestExecuteStopsBeforeSolutionWhenPostPreconditionHandoffFails(t *testing.T) {
	stateRoot := t.TempDir()
	workspace := createWorkspace(t)
	releaseRoot := createReleaseSource(t, "")
	runtimeRoot := createRuntime(t)
	record := createOperation(t, stateRoot, workspace, releaseRoot, []plan.Step{
		{Component: "precondition", Playbook: expectedPlaybooks["precondition"]},
		{Component: "app", Playbook: expectedPlaybooks["app"]},
	})
	var output bytes.Buffer
	completed, err := Execute(Options{
		StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: runtimeRoot, Stdout: &output, Stderr: &output, Now: fixedClock(),
		AfterPrecondition: func(document plan.Document, root string) error {
			if root != releaseRoot || document.SiteID != "customer-a" {
				t.Fatalf("handoff context = root %q, document %#v", root, document)
			}
			return errors.New("Argo CD handoff declined")
		},
	}, record)
	if err == nil || !strings.Contains(err.Error(), "handoff declined") {
		t.Fatalf("Execute() error = %v", err)
	}
	if completed.Status != operation.Failed {
		t.Fatalf("operation status = %q", completed.Status)
	}
	if strings.Count(output.String(), "ARGS=") != 1 || strings.Contains(output.String(), expectedPlaybooks["app"]) {
		t.Fatalf("Solution step ran after declined handoff: %q", output.String())
	}
}

func TestExecuteStopsBeforeRunningWhenPrerequisiteFails(t *testing.T) {
	stateRoot := t.TempDir()
	record := createOperation(t, stateRoot, createWorkspace(t), createReleaseSource(t, ""), []plan.Step{{Component: "infra", Playbook: expectedPlaybooks["infra"]}})
	completed, err := Execute(Options{
		StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: createRuntime(t),
		Prerequisite: func(plan.Document) error { return errors.New("APT prerequisite failed") },
	}, record)
	if err == nil || !strings.Contains(err.Error(), "APT prerequisite failed") {
		t.Fatalf("Execute() error = %v", err)
	}
	if completed.Status != operation.Planned || !completed.StartedAt.IsZero() {
		t.Fatalf("completed operation = %#v", completed)
	}
	loaded, err := operation.Load(stateRoot, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != operation.Planned || loaded.LogDirectory != "" {
		t.Fatalf("stored operation = %#v", loaded)
	}
}

func TestExecuteStopsBeforeNextStepWhenLocalHarborUnavailable(t *testing.T) {
	stateRoot := t.TempDir()
	record := createOperation(t, stateRoot, createWorkspace(t), createReleaseSource(t, ""), []plan.Step{
		{Component: "precondition", Playbook: expectedPlaybooks["precondition"]},
		{Component: "infra", Playbook: expectedPlaybooks["infra"]},
	})
	var output bytes.Buffer
	var seen []string
	completed, err := Execute(Options{
		StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: createRuntime(t), Stdout: &output, Stderr: &output,
		BeforeStep: func(_ plan.Document, component string) error {
			seen = append(seen, component)
			if component == "infra" {
				return errors.New("Harbor logger not ready")
			}
			return nil
		},
	}, record)
	if err == nil || !strings.Contains(err.Error(), "Harbor logger not ready") || completed.Status != operation.Failed {
		t.Fatalf("unexpected result: status=%s error=%v", completed.Status, err)
	}
	if strings.Join(seen, ",") != "precondition,infra" || strings.Contains(output.String(), expectedPlaybooks["infra"]) {
		t.Fatal("playbook ran after failed readiness check")
	}
}

func TestExecutePassesOnlyStagedAppOverrideVars(t *testing.T) {
	stateRoot := t.TempDir()
	workspace := createWorkspace(t)
	releaseRoot := createReleaseSource(t, "")
	runtimeRoot := createRuntime(t)
	valuesPath := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(valuesPath, []byte("token: secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	overrides, err := fieldoverride.Parse(nil, []string{"app=" + valuesPath}, []string{"app:replicaCount=2"}, map[string]bool{"app": true})
	if err != nil {
		t.Fatal(err)
	}
	document := plan.Document{
		SchemaVersion: plan.SchemaVersion, SiteID: "customer-a", Workspace: workspace,
		ReleaseVersion: "3.2.0", ReleaseRoot: releaseRoot,
		Steps:     []plan.Step{{Component: "app", Playbook: expectedPlaybooks["app"]}},
		Overrides: overrides.Public(), OverrideInputs: overrides,
		AnsibleExtraVars: []string{"eva_site_id=customer-a"},
		Environment:      map[string]string{"EVA_SITE_ID": "customer-a", "EVA_WORKSPACE_ROOT": workspace},
	}
	record, err := operation.Create(stateRoot, document, fixedClock()())
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, err := Execute(Options{StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: runtimeRoot, Stdout: &output, Stderr: &output, Now: fixedClock()}, record); err != nil {
		t.Fatal(err)
	}
	loaded, err := operation.LoadPlan(stateRoot, record)
	if err != nil {
		t.Fatal(err)
	}
	varsPath := loaded.Overrides["app"].AnsibleVarsPath
	if !strings.Contains(output.String(), "@"+varsPath) {
		t.Fatalf("managed Ansible arguments = %q, want staged vars %q", output.String(), varsPath)
	}
	if strings.Contains(output.String(), valuesPath) {
		t.Fatalf("managed Ansible arguments leaked source path: %q", output.String())
	}
}

func createOperation(t *testing.T, stateRoot, workspace, releaseRoot string, steps []plan.Step) operation.Record {
	t.Helper()
	record, err := operation.Create(stateRoot, plan.Document{
		SchemaVersion: plan.SchemaVersion, SiteID: "customer-a", Workspace: workspace,
		ReleaseVersion: "3.2.0", ReleaseRoot: releaseRoot, Steps: steps,
		AnsibleExtraVars: []string{"eva_site_id=customer-a"},
		Environment:      map[string]string{"EVA_SITE_ID": "customer-a", "EVA_WORKSPACE_ROOT": workspace},
	}, time.Date(2026, 9, 12, 1, 2, 3, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func createWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "inventory")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "inventory.ini"), []byte("[local]\nlocalhost ansible_connection=local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func createReleaseSource(t *testing.T, behavior string) string {
	t.Helper()
	root := t.TempDir()
	for component, path := range expectedPlaybooks {
		fullPath := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte("# "+component+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "ansible.cfg"), []byte("[defaults]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if behavior != "" {
		if err := os.WriteFile(filepath.Join(root, "fail"), []byte(behavior), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func createRuntime(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	paths := map[string]string{
		"ansible-playbook": "venv/bin/ansible-playbook", "helm": "bin/helm", "kubectl": "bin/kubectl", "kustomize": "bin/kustomize", "oras": "bin/oras",
	}
	for name, path := range paths {
		fullPath := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		contents := "#!/bin/sh\nprintf 'EVA_REPO_ROOT=%s\\n' \"$EVA_REPO_ROOT\"\nprintf 'EVA_RUNTIME_ROOT=%s\\n' \"$EVA_RUNTIME_ROOT\"\nprintf 'ANSIBLE_COLLECTIONS_PATH=%s\\n' \"$ANSIBLE_COLLECTIONS_PATH\"\nprintf 'ANSIBLE_LOG_PATH=%s\\n' \"$ANSIBLE_LOG_PATH\"\nprintf 'PATH=%s\\n' \"$PATH\"\nprintf 'ARGS=%s\\n' \"$*\"\n"
		if name == "ansible-playbook" {
			contents += "if [ -f \"$EVA_REPO_ROOT/fail\" ]; then exit 7; fi\n"
		}
		if err := os.WriteFile(fullPath, []byte(contents), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	contents := "schema_version: v1\nversion: 3.2.0\ntools:\n"
	for name, path := range paths {
		contents += "  " + name + ": " + path + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, "runtime.yaml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func fixedClock() func() time.Time {
	now := time.Date(2026, 9, 12, 1, 2, 4, 0, time.UTC)
	return func() time.Time { return now }
}

func TestExecuteRecordsInterruptedStepAsFailed(t *testing.T) {
	stateRoot := t.TempDir()
	workspace := createWorkspace(t)
	releaseRoot := createReleaseSource(t, "")
	runtimeRoot := createRuntime(t)
	started := filepath.Join(t.TempDir(), "started")
	script := "#!/bin/sh\n: > " + started + "\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(runtimeRoot, "venv/bin/ansible-playbook"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	record := createOperation(t, stateRoot, workspace, releaseRoot, []plan.Step{
		{Component: "infra", Playbook: expectedPlaybooks["infra"]},
		{Component: "app", Playbook: expectedPlaybooks["app"]},
	})

	type outcome struct {
		record operation.Record
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		completed, err := Execute(Options{StateRoot: stateRoot, LogRoot: t.TempDir(), RuntimeRoot: runtimeRoot, Now: fixedClock()}, record)
		done <- outcome{completed, err}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("step did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	running, err := operation.Load(stateRoot, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if liveness, err := operation.RunLiveness(stateRoot, running); err != nil || liveness != operation.LivenessActive {
		t.Fatalf("liveness while running = %q, %v", liveness, err)
	}

	// What Ctrl+C delivers to the eva process.
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	var result outcome
	select {
	case result = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Execute did not return after SIGINT")
	}
	if result.err == nil || !strings.Contains(result.err.Error(), "interrupted") {
		t.Fatalf("Execute() error = %v, want interrupted", result.err)
	}
	stored, err := operation.Load(stateRoot, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != operation.Failed || stored.ResultPath == "" {
		t.Fatalf("stored operation = %+v, want failed with result", stored)
	}
	contents, err := os.ReadFile(stored.ResultPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(contents), "component:") != 1 {
		t.Fatalf("interrupted run must not continue to later steps: %s", contents)
	}
}

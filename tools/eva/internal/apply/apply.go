package apply

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"eva-deployer/tools/eva/internal/argocd"
	"eva-deployer/tools/eva/internal/fieldoverride"
	"eva-deployer/tools/eva/internal/operation"
	"eva-deployer/tools/eva/internal/plan"
	"eva-deployer/tools/eva/internal/remote"
	"eva-deployer/tools/eva/internal/runtime"
	"eva-deployer/tools/eva/internal/workspace"
)

const DefaultLogRoot = "/var/log/eva/operations"

var expectedPlaybooks = map[string]string{
	"precondition": "src/infra/playbooks/site_precondition.yaml",
	"infra":        "src/infra/playbooks/site_infra.yaml",
	"gpu":          "src/infra/playbooks/site_gpu_prepare.yaml",
	"config":       "src/solution/playbooks/site_eva_config.yaml",
	"iam":          "src/solution/playbooks/site_eva_iam.yaml",
	"agent":        "src/solution/playbooks/site_eva_agent.yaml",
	"vision":       "src/solution/playbooks/site_eva_vision.yaml",
	"app":          "src/solution/playbooks/site_eva_app.yaml",
	"dock":         "src/solution/playbooks/site_eva_dock.yaml",
	"n8n":          "src/solution/playbooks/site_n8n.yaml",
}

type Options struct {
	StateRoot         string
	LogRoot           string
	RuntimeRoot       string
	ArgoCDReceiptRoot string
	Prerequisite      func(plan.Document) error
	// AfterPrecondition runs after the target precondition step succeeds and
	// before any remaining installation step. It is used for interactive
	// preflight actions which must not run before target state is collected.
	AfterPrecondition func(plan.Document, string) error
	// Checked before each component so reboots and Docker transport changes
	// cannot silently leave Local image supply unavailable for the next step.
	BeforeStep func(plan.Document, string) error
	Stdout     io.Writer
	Stderr     io.Writer
	Now        func() time.Time
}

// RunPrecondition executes only the target precondition playbook. It does not
// create an installation operation, making it suitable for explicit checks
// that must be completed before eva install.
func RunPrecondition(options Options, document plan.Document) (string, error) {
	if options.Stdout == nil {
		options.Stdout = io.Discard
	}
	if options.Stderr == nil {
		options.Stderr = io.Discard
	}
	preconditionDocument := document
	preconditionDocument.Steps = []plan.Step{{Component: "precondition", Playbook: expectedPlaybooks["precondition"]}}
	for _, step := range document.Steps {
		if step.Component == "precondition" {
			preconditionDocument.Steps[0].Targets = step.Targets
			break
		}
	}
	resolvedRuntime, inventory, releaseRoot, err := preflight(options.RuntimeRoot, preconditionDocument)
	if err != nil {
		return "", err
	}
	ansiblePath, err := resolvedRuntime.ToolPath("ansible-playbook")
	if err != nil {
		return "", err
	}
	args := ansibleArgs(inventory, filepath.Join(releaseRoot, expectedPlaybooks["precondition"]), document.AnsibleExtraVars, "")
	if targets := preconditionDocument.Steps[0].Targets; len(targets) != 0 {
		args = append(args, "--limit", strings.Join(targets, ","))
	}
	command := exec.Command(ansiblePath, args...)
	command.Dir = releaseRoot
	// Explicit preflight has no operation log. Ansible resolves an empty
	// ANSIBLE_LOG_PATH to the working directory; disable its file logger instead.
	command.Env = commandEnvironment(document, releaseRoot, os.DevNull, resolvedRuntime)
	command.Stdout = options.Stdout
	command.Stderr = options.Stderr
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("run precondition: %w", err)
	}
	return releaseRoot, nil
}

func Execute(options Options, record operation.Record) (operation.Record, error) {
	if record.Status != operation.Planned {
		return record, fmt.Errorf("operation %s has status %q; only planned operations can be applied", record.ID, record.Status)
	}
	if options.StateRoot == "" {
		options.StateRoot = operation.DefaultRoot
	}
	if options.LogRoot == "" {
		options.LogRoot = DefaultLogRoot
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Stdout == nil {
		options.Stdout = io.Discard
	}
	if options.Stderr == nil {
		options.Stderr = io.Discard
	}

	document, err := operation.LoadPlan(options.StateRoot, record)
	if err != nil {
		return record, err
	}
	if options.Prerequisite != nil {
		if err := options.Prerequisite(document); err != nil {
			return record, err
		}
	}
	resolvedRuntime, inventory, releaseRoot, err := preflight(options.RuntimeRoot, document)
	if err != nil {
		return record, err
	}
	ansiblePath, err := resolvedRuntime.ToolPath("ansible-playbook")
	if err != nil {
		return record, err
	}
	overrideVars, err := overrideVars(record, document)
	if err != nil {
		return record, err
	}
	handoffVars, err := appHandoffVars(document, options.ArgoCDReceiptRoot)
	if err != nil {
		return record, err
	}
	logDirectory, err := operationLogDirectory(options.LogRoot, record.ID)
	if err != nil {
		return record, err
	}
	combinedLog, err := openPrivate(filepath.Join(logDirectory, "ansible.log"))
	if err != nil {
		return record, err
	}
	defer combinedLog.Close()
	internalLogPath := filepath.Join(logDirectory, "ansible-internal.log")
	internalLog, err := openPrivate(internalLogPath)
	if err != nil {
		return record, err
	}
	if err := internalLog.Close(); err != nil {
		return record, fmt.Errorf("close Ansible internal log: %w", err)
	}

	// Taken before the record says running, so a running record without a
	// held lock always means the process died before recording a result.
	runLock, err := operation.AcquireRunLock(options.StateRoot, record.ID)
	if err != nil {
		return record, err
	}
	defer runLock.Release()
	// Ctrl+C, kill, or an SSH disconnect must still end in a recorded failed
	// result (retryable) instead of a record left running forever.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(interrupts)

	startedAt := options.Now().UTC()
	record.Status = operation.Running
	record.StartedAt = startedAt
	record.UpdatedAt = startedAt
	record.LogDirectory = logDirectory
	if err := operation.Update(options.StateRoot, record); err != nil {
		return record, err
	}

	result := operation.Result{Status: operation.Running, StartedAt: startedAt}
	for _, step := range document.Steps {
		select {
		case received := <-interrupts:
			return finish(options, record, result, operation.Failed, fmt.Errorf("interrupted by %s before component %q", received, step.Component))
		default:
		}
		stepStartedAt := options.Now().UTC()
		if options.BeforeStep != nil {
			if err := options.BeforeStep(document, step.Component); err != nil {
				return finish(options, record, result, operation.Failed, fmt.Errorf("before component %q: %w", step.Component, err))
			}
		}
		args := ansibleArgs(inventory, filepath.Join(releaseRoot, step.Playbook), document.AnsibleExtraVars, overrideVars[step.Component])
		if step.Component == "app" && handoffVars != "" {
			args = append(args, "-e", handoffVars)
		}
		if len(step.Targets) != 0 {
			args = append(args, "--limit", strings.Join(step.Targets, ","))
		}
		command := exec.Command(ansiblePath, args...)
		command.Dir = releaseRoot
		command.Env = commandEnvironment(
			document,
			releaseRoot,
			internalLogPath,
			resolvedRuntime,
		)
		output := io.MultiWriter(options.Stdout, combinedLog)
		command.Stdout = output
		command.Stderr = io.MultiWriter(options.Stderr, combinedLog)
		command.ExtraFiles = []*os.File{runLock.File()}
		received, err := runInterruptible(command, interrupts)
		stepResult := operation.StepResult{
			Component:   step.Component,
			Playbook:    step.Playbook,
			StartedAt:   stepStartedAt,
			CompletedAt: options.Now().UTC(),
			ExitCode:    exitCode(err),
		}
		result.Steps = append(result.Steps, stepResult)
		if received != nil {
			return finish(options, record, result, operation.Failed, fmt.Errorf("apply component %q interrupted by %s", step.Component, received))
		}
		if err != nil {
			return finish(options, record, result, operation.Failed, fmt.Errorf("apply component %q: %w", step.Component, err))
		}
		if step.Component == "precondition" && options.AfterPrecondition != nil {
			if err := options.AfterPrecondition(document, releaseRoot); err != nil {
				return finish(options, record, result, operation.Failed, fmt.Errorf("post-precondition handoff: %w", err))
			}
		}
	}
	return finish(options, record, result, operation.Succeeded, nil)
}

func appHandoffVars(document plan.Document, receiptRoot string) (string, error) {
	for _, step := range document.Steps {
		if step.Component != "app" {
			continue
		}
		paths, err := argocd.WorkspaceReceiptPaths(document.Workspace, document.SiteID, receiptRoot)
		if err != nil {
			return "", fmt.Errorf("resolve EVA App Argo CD handoff paths: %w", err)
		}
		if len(paths) == 0 {
			return "", nil // Legacy inventories retain their explicit/site receipt path.
		}
		contents, err := json.Marshal(map[string]any{"eva_argocd_handoff_paths": paths})
		return string(contents), err
	}
	return "", nil
}

func preflight(runtimeRoot string, document plan.Document) (runtime.Resolved, string, string, error) {
	resolvedRuntime, err := runtime.Resolve(runtimeRoot)
	if err != nil {
		return runtime.Resolved{}, "", "", err
	}
	releaseRoot, err := filepath.Abs(document.ReleaseRoot)
	if err != nil {
		return runtime.Resolved{}, "", "", fmt.Errorf("resolve plan release root: %w", err)
	}
	if err := requireRegular(filepath.Join(releaseRoot, "ansible.cfg")); err != nil {
		return runtime.Resolved{}, "", "", fmt.Errorf("prepared Release source is invalid: %w", err)
	}
	inventory := filepath.Join(document.Workspace, "inventory", "inventory.ini")
	if err := requireRegular(inventory); err != nil {
		return runtime.Resolved{}, "", "", fmt.Errorf("workspace inventory is invalid: %w", err)
	}
	for _, step := range document.Steps {
		expected, ok := expectedPlaybooks[step.Component]
		if !ok || step.Playbook != expected {
			return runtime.Resolved{}, "", "", fmt.Errorf("operation plan has invalid step %q (%s)", step.Component, step.Playbook)
		}
		seen := make(map[string]bool)
		for _, target := range step.Targets {
			if workspace.ValidateConfigureTargetName(target) != nil || seen[target] {
				return runtime.Resolved{}, "", "", errors.New("operation step targets must be distinct literal inventory aliases")
			}
			seen[target] = true
		}
		playbook, err := playbookPath(releaseRoot, step.Playbook)
		if err != nil {
			return runtime.Resolved{}, "", "", fmt.Errorf("operation step %q: %w", step.Component, err)
		}
		if err := requireRegular(playbook); err != nil {
			return runtime.Resolved{}, "", "", fmt.Errorf("prepared Release source is invalid: %w", err)
		}
	}
	return resolvedRuntime, inventory, releaseRoot, nil
}

// runInterruptible runs command, forwarding a termination signal to it (it
// may not share the terminal's process group) and reporting the signal so the
// caller records the step as interrupted once the child has exited.
func runInterruptible(command *exec.Cmd, interrupts <-chan os.Signal) (os.Signal, error) {
	if err := command.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	var received os.Signal
	for {
		select {
		case err := <-done:
			return received, err
		case signal := <-interrupts:
			received = signal
			_ = command.Process.Signal(signal)
		}
	}
}

func finish(options Options, record operation.Record, result operation.Result, status string, applyErr error) (operation.Record, error) {
	completedAt := options.Now().UTC()
	result.Status = status
	result.CompletedAt = completedAt
	resultPath, resultErr := operation.WriteResult(options.StateRoot, record, result)
	record.Status = status
	record.CompletedAt = completedAt
	record.UpdatedAt = completedAt
	if resultErr == nil {
		record.ResultPath = resultPath
	}
	if updateErr := operation.Update(options.StateRoot, record); updateErr != nil {
		return record, updateErr
	}
	if resultErr != nil {
		return record, resultErr
	}
	return record, applyErr
}

func operationLogDirectory(root, operationID string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve operation log root: %w", err)
	}
	directory := filepath.Join(absRoot, operationID)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", fmt.Errorf("create operation log directory: %w", err)
	}
	return directory, nil
}

func openPrivate(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create private log %s: %w", path, err)
	}
	return file, nil
}

func overrideVars(record operation.Record, document plan.Document) (map[string]string, error) {
	paths := make(map[string]string, len(document.Overrides))
	operationDirectory := filepath.Dir(record.PlanPath)
	for component, override := range document.Overrides {
		if !overrideComponent(component) {
			return nil, fmt.Errorf("operation plan has unsupported override component %q", component)
		}
		if override.AnsibleVarsPath == "" {
			return nil, fmt.Errorf("operation plan override for %q has no staged variables", component)
		}
		if err := requireOperationFile(operationDirectory, override.AnsibleVarsPath); err != nil {
			return nil, fmt.Errorf("operation plan override for %q: %w", component, err)
		}
		for _, file := range []*fieldoverride.File{override.Chart, override.Values} {
			if file != nil {
				if err := requireOperationFile(operationDirectory, file.StagedPath); err != nil {
					return nil, fmt.Errorf("operation plan override for %q: %w", component, err)
				}
			}
		}
		paths[component] = "@" + override.AnsibleVarsPath
	}
	return paths, nil
}

func overrideComponent(component string) bool {
	switch component {
	case "iam", "app", "agent", "vision", "dock":
		return true
	default:
		return false
	}
}

func requireOperationFile(directory, path string) error {
	relative, err := filepath.Rel(directory, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("staged override path escapes the operation directory")
	}
	return requireRegular(path)
}

func ansibleArgs(inventory, playbook string, extraVars []string, overrideVars string) []string {
	args := []string{"-i", inventory, playbook}
	for _, value := range extraVars {
		args = append(args, "-e", value)
	}
	if overrideVars != "" {
		args = append(args, "-e", overrideVars)
	}
	return args
}

func commandEnvironment(
	document plan.Document,
	releaseRoot string,
	internalLogPath string,
	resolvedRuntime runtime.Resolved,
) []string {
	values := make(map[string]string, len(document.Environment)+5)
	for _, entry := range os.Environ() {
		name, value, found := strings.Cut(entry, "=")
		if found {
			values[name] = value
		}
	}
	for name, value := range document.Environment {
		values[name] = value
	}
	values["EVA_REPO_ROOT"] = releaseRoot
	// Sources in a prepared Release intentionally contain no scripts. Supply
	// the installed Tool's versioned helper root to roles that copy backends
	// to a target (Local Vision publishing), rather than guessing a checkout.
	delete(values, "EVA_REMOTE_LIBEXEC_ROOT")
	if backend, err := remote.ResolveBackend("scripts/publish/push_vision_models_to_harbor.sh"); err == nil {
		values["EVA_REMOTE_LIBEXEC_ROOT"] = filepath.Dir(filepath.Dir(filepath.Dir(backend)))
	}
	values["EVA_RUNTIME_ROOT"] = resolvedRuntime.Root
	// Use the running Tool, rather than a target PATH lookup, for the shared
	// repository repair helper copied to Online SSH installation targets.
	values["EVA_TOOL_EXECUTABLE"] = ""
	if executable, err := os.Executable(); err == nil {
		if canonical, err := filepath.EvalSymlinks(executable); err == nil {
			values["EVA_TOOL_EXECUTABLE"] = canonical
		}
	}
	values["ANSIBLE_LOG_PATH"] = internalLogPath
	values["ANSIBLE_COLLECTIONS_PATH"] = prependPath(
		resolvedRuntime.CollectionPath(),
		values["ANSIBLE_COLLECTIONS_PATH"],
	)
	if document.Environment["KUBECONFIG"] != "" {
		// Local cluster modules need the same Python/PyYAML as controller helpers.
		values["ANSIBLE_PYTHON_INTERPRETER"] = filepath.Join(resolvedRuntime.Root, "venv", "bin", "python")
	}
	pathEntries := resolvedRuntime.ToolDirectories()
	if values["PATH"] != "" {
		pathEntries = append(pathEntries, values["PATH"])
	}
	values["PATH"] = strings.Join(
		pathEntries,
		string(os.PathListSeparator),
	)
	environment := make([]string, 0, len(values))
	for name, value := range values {
		environment = append(environment, name+"="+value)
	}
	return environment
}

func prependPath(path, existing string) string {
	if existing == "" {
		return path
	}
	return path + string(os.PathListSeparator) + existing
}

func playbookPath(root, relativePath string) (string, error) {
	if filepath.IsAbs(relativePath) {
		return "", errors.New("playbook path must be relative to the Release source")
	}
	path := filepath.Clean(filepath.Join(root, relativePath))
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("playbook path escapes the Release source")
	}
	return path, nil
}

func requireRegular(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", path)
	}
	return nil
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return exitError.ExitCode()
	}
	return -1
}

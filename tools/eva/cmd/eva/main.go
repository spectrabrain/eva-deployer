package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"eva-deployer/tools/eva/internal/access"
	"eva-deployer/tools/eva/internal/airgap"
	"eva-deployer/tools/eva/internal/apply"
	"eva-deployer/tools/eva/internal/apt"
	"eva-deployer/tools/eva/internal/backup"
	"eva-deployer/tools/eva/internal/fieldoverride"
	"eva-deployer/tools/eva/internal/health"
	"eva-deployer/tools/eva/internal/inspect"
	"eva-deployer/tools/eva/internal/operation"
	"eva-deployer/tools/eva/internal/plan"
	"eva-deployer/tools/eva/internal/release"
	"eva-deployer/tools/eva/internal/remote"
	"eva-deployer/tools/eva/internal/runtime"
	"eva-deployer/tools/eva/internal/workspace"
)

var (
	version                           = "0.1.0-migration"
	commit                            = "unknown"
	buildDate                         = "unknown"
	newAPTService                     = apt.NewService
	stdinStat                         = func() (os.FileInfo, error) { return os.Stdin.Stat() }
	newRemoteService                  = remote.NewService
	newRemoteInstallerService         = remote.NewInstallerService
	newRemotePrepareService           = remote.NewPrepareService
	newRemoteVerifyService            = remote.NewVerifyService
	newRemoteBootstrapService         = remote.NewBootstrapService
	newRemoteTargetStore              = remote.NewTargetStore
	newRemoteTargetVerifier           = remote.NewTargetVerifier
	remoteTargetRegistryRoot          = remote.DefaultTargetRegistryRoot
	remoteTargetCredentialRoot        = remote.DefaultTargetCredentialRoot
	remoteTargetEffectiveUID          = os.Geteuid
	defaultRemoteBootstrapReceiptPath = remote.DefaultHarborReceiptPath
	defaultRemoteAWSCredentialPath    = remote.DefaultManagedAWSCredentialPath
	validateRemoteAWSCredential       = remote.ValidateAWSCredential
	requestPreparationAWSCredential   = func() (remote.AWSCredential, error) {
		return promptPreparationAWSCredential(os.Stdin, os.Stderr, func() (string, error) {
			secret, err := term.ReadPassword(int(os.Stdin.Fd()))
			return string(secret), err
		})
	}
	materializeRemotePayload         = remote.MaterializeTargetPayload
	bootstrapRemoteRuntime           = remote.BootstrapTargetRuntime
	runArgoCDPrecondition            = apply.RunPrecondition
	defaultCurrentReleaseReceiptPath = release.DefaultCurrentReceiptPath
	defaultRemoteInboxRoot           = release.DefaultRemoteInboxRoot
	defaultWorkspaceCacheRoot        = workspace.DefaultCacheRoot
	currentReleaseNow                = time.Now
	prepareAirgapBundle              = func(ctx context.Context, options airgap.Options) (string, error) {
		return airgap.NewService().Prepare(ctx, options)
	}
)

type displayedError struct {
	message string
}

func (err *displayedError) Error() string {
	return err.message
}

func usage() {
	fmt.Println("EVA CLI")
	fmt.Println("")
	fmt.Println("Available commands:")
	fmt.Println("  config sample [--mode online|remote|local] [--iam install|external] [--address shared|separate] [--protocol http|https] [--output FILE]")
	fmt.Println("  workspace <validate|show|ansible-vars|env> [--config FILE | --site ID | --workspace PATH]")
	fmt.Println("  release <validate|show|prepare|env|import-airgap> [--release PATH]")
	fmt.Println("  airgap prepare [--release PATH] [--output FILE.tar.gz] --vllm-profile PROFILE [--driver-package PACKAGE] [--display-mode-selector FILE.zip] --yes")
	fmt.Println("  local prepare --config FILE [--release PATH] --yes")
	fmt.Println("  remote bootstrap [--registry HOST[:PORT]] --yes [--replace-registry]")
	fmt.Println("  remote publish [RELEASE_PATH] [--registry HOST[:PORT]] --target TARGET")
	fmt.Println("  remote target list | <add|verify> NAME | remove NAME [--yes]")
	fmt.Println("  remote prepare [RELEASE_PATH] [--registry HOST[:PORT]]")
	fmt.Println("  remote verify [RELEASE_PATH] [--registry HOST[:PORT]]")
	fmt.Println("  install configure [--output FILE]  (interactive installer scaffold; defaults to $HOME/eva-install.yaml)")
	fmt.Println("  install [--release PATH|RELEASE_PATH] --config FILE|--site ID|--workspace PATH [--component NAME] [--chart COMPONENT=PATH] [--values COMPONENT=PATH] [--set COMPONENT:KEY=VALUE] [--yes]")
	fmt.Println("  plan [RELEASE_PATH] --config FILE|--site ID|--workspace PATH [--component NAME] [--chart COMPONENT=PATH] [--values COMPONENT=PATH] [--set COMPONENT:KEY=VALUE] [--output PATH | --save]")
	fmt.Println("  apply [--yes] [--state-root PATH] [--log-root PATH] [--runtime-root PATH] [OPERATION_ID]")
	fmt.Println("  retry [--yes] [--state-root PATH] [--log-root PATH] [--runtime-root PATH] [OPERATION_ID]")
	fmt.Println("  status [--state-root PATH] [OPERATION_ID]")
	fmt.Println("  inspect [paths|operations|files|values|config|plan|result|logs] [options]")
	fmt.Println("  backup [list|show|values] [--root PATH] [--site ID] [--component NAME] [--namespace NS] [--version VERSION] [--release NAME] [--latest | --path DIR]")
	fmt.Println("  check [--verbose] [--state-root PATH] [--runtime-root PATH]")
	fmt.Println("  preflight gpu [--config FILE] [--release PATH]  (defaults to current server; --config selects configured GPU targets)")
	fmt.Println("  preflight argocd --config FILE|--site ID|--workspace PATH [--release PATH] [--runtime-root PATH]")
	fmt.Println("  troubleshoot apt [--fix-known --yes]")
	fmt.Println("  verify [--release PATH | RELEASE_PATH]")
	fmt.Println("  runtime <install|bootstrap|validate|show> [--runtime-root PATH]")
	fmt.Println("  shell [--runtime-root PATH] [--site ID|--workspace PATH] [--release PATH] [--command CMD]")
	fmt.Println("  exec [--runtime-root PATH] <ansible-playbook|helm|kubectl|kustomize|oras> [args...]")
	fmt.Println("  version")
	fmt.Println("  help")
	fmt.Println("")
	fmt.Println("Without --workspace, --site resolves /etc/eva/sites/<site-id>.")
	fmt.Println("--config accepts one private installer YAML; all environments use Workspace/Plan/Ansible.")
	fmt.Println("Install orchestration and Runtime bootstrap are added incrementally.")
}

func main() {
	if handled, err := remote.ServeAskpassIfRequested(os.Stdout); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:]); err != nil {
		var displayed *displayedError
		if errors.As(err, &displayed) {
			fmt.Fprintln(os.Stderr, displayed.message)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}

	switch args[0] {
	case "version":
		fmt.Printf("%s (commit=%s build_date=%s)\n", version, commit, buildDate)
		return nil
	case "help", "--help", "-h":
		usage()
		return nil
	case "config":
		return runConfig(args[1:])
	case "workspace":
		return runWorkspace(args[1:])
	case "release":
		return runRelease(args[1:])
	case "airgap":
		return runAirgap(args[1:])
	case "local":
		return runLocal(args[1:])
	case "internal":
		return runInternal(args[1:])
	case "remote":
		return runRemote(args[1:])
	case "install":
		return runInstall(args[1:])
	case "plan":
		return runPlan(args[1:])
	case "apply":
		return runApply(args[1:])
	case "retry":
		return runRetry(args[1:])
	case "status":
		return runStatus(args[1:])
	case "inspect":
		return inspect.Run(args[1:], os.Stdout, os.Stderr)
	case "backup":
		return backup.Run(args[1:], os.Stdout, os.Stderr)
	case "check":
		return runCheck(args[1:])
	case "preflight":
		return runPreflight(args[1:])
	case "troubleshoot":
		return runTroubleshoot(args[1:])
	case "verify":
		return runVerify(args[1:])
	case "runtime":
		return runRuntime(args[1:])
	case "shell":
		return runShell(args[1:])
	case "exec":
		return runExec(args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

// runInternal contains installer-only commands. They are deliberately absent
// from normal help because receipt lifecycle is owned by eva-tool-installer.
// The installer verifies checksums.sha256 over the whole Release once before
// calling them, so Release commands below use ResolveWithVerifiedManifest and
// never re-hash multi-GB artifacts such as eva-offline.
func runInternal(args []string) error {
	if len(args) == 0 {
		return errors.New("internal command is required")
	}
	if args[0] == "ensure-apt-repositories" {
		if len(args) != 1 {
			return errors.New("internal ensure-apt-repositories does not accept arguments")
		}
		changed, err := newAPTService().Ensure(os.Stderr)
		if err != nil {
			return err
		}
		fmt.Printf("{\"changed\":%t}\n", changed)
		return nil
	}
	flags := flag.NewFlagSet("internal "+args[0], flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	releaseRoot := flags.String("release", "", "Release directory")
	selectedBy := flags.String("selected-by", "", "Current Release selector")
	backup := flags.String("backup", "", "Current Release receipt backup")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected internal arguments: %s", strings.Join(flags.Args(), " "))
	}
	switch args[0] {
	case "verify-installer-release":
		if *releaseRoot == "" || *selectedBy != "" || *backup != "" {
			return errors.New("internal verify-installer-release requires only --release")
		}
		_, err := release.ResolveWithVerifiedManifest(*releaseRoot)
		return err
	case "register-current-release":
		if *releaseRoot == "" || *selectedBy == "" || *backup != "" {
			return errors.New("internal register-current-release requires --release and --selected-by")
		}
		resolved, err := release.ResolveWithVerifiedManifest(*releaseRoot)
		if err != nil {
			return err
		}
		receiptPath := internalCurrentReceiptPath()
		if err := release.WriteCurrentReceiptWithVerifiedManifest(receiptPath, resolved, *selectedBy, currentReleaseNow()); err != nil {
			return err
		}
		_, loaded, err := release.LoadCurrentRelease(receiptPath)
		if err != nil {
			return fmt.Errorf("verify registered Current Release: %w", err)
		}
		if loaded.Root != resolved.Root {
			return errors.New("registered Current Release root does not match requested Release")
		}
		return nil
	case "validate-current-release":
		if *selectedBy != "" || *backup != "" {
			return errors.New("internal validate-current-release accepts only optional --release")
		}
		_, loaded, err := release.LoadCurrentRelease(internalCurrentReceiptPath())
		if err != nil {
			return err
		}
		if *releaseRoot != "" {
			expected, err := release.ResolveWithVerifiedManifest(*releaseRoot)
			if err != nil {
				return err
			}
			if loaded.Root != expected.Root || loaded.Metadata.Version != expected.Metadata.Version {
				return errors.New("Current Release does not match requested Release")
			}
		}
		return nil
	case "validate-replaceable-current-release":
		if *releaseRoot == "" || *selectedBy != "" || *backup != "" {
			return errors.New("internal validate-replaceable-current-release requires only --release")
		}
		_, err := release.ValidateReplaceableCurrentReceiptWithVerifiedManifest(internalCurrentReceiptPath(), *releaseRoot)
		return err
	case "restore-current-release":
		if *backup == "" || *releaseRoot == "" || *selectedBy != "" {
			return errors.New("internal restore-current-release requires --backup and --release")
		}
		return release.RestoreCurrentReceiptWithVerifiedManifest(internalCurrentReceiptPath(), *backup, *releaseRoot)
	case "clear-current-release":
		if *releaseRoot != "" || *selectedBy != "" || *backup != "" {
			return errors.New("internal clear-current-release accepts no options")
		}
		return release.ClearCurrentReceipt(internalCurrentReceiptPath())
	default:
		return fmt.Errorf("unknown internal command %q", args[0])
	}
}

func internalCurrentReceiptPath() string {
	// This is intentionally only consumed by hidden installer commands so the
	// isolated installer contract test can avoid the production state root.
	if path := os.Getenv("EVA_INTERNAL_CURRENT_RELEASE_RECEIPT_PATH"); path != "" {
		return path
	}
	return defaultCurrentReleaseReceiptPath
}

func runRemote(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		remoteUsage()
		return nil
	}
	switch args[0] {
	case "bootstrap":
		return runRemoteBootstrap(args[1:])
	case "publish":
		return runRemotePublish(args[1:])
	case "prepare":
		return runRemotePrepare(args[1:])
	case "verify":
		return runRemoteVerify(args[1:])
	case "target":
		return runRemoteTarget(args[1:])
	default:
		return fmt.Errorf("unknown remote command %q", args[0])
	}
}

func remoteUsage() {
	fmt.Println("Usage: eva remote <bootstrap|publish|prepare|verify|target> [RELEASE_PATH]")
	fmt.Println("")
	fmt.Println("target add registers a managed Remote Target; target verify checks SSH, sudo, platform, and storage.")
	fmt.Println("Managed Target publish accepts --target NAME. Direct USER@HOST remains compatible for key/passwordless transport.")
}

func remoteTargetUsage() {
	fmt.Println("Usage: eva remote target list")
	fmt.Println("       eva remote target <add|verify> NAME")
	fmt.Println("       eva remote target remove NAME [--yes]")
	fmt.Println("")
	fmt.Println("list shows registered Targets without credentials. add stores credentials only in the root-only Main Target registry. verify performs no registry writes. remove deletes one Target's configuration and credentials.")
}

func runRemoteTarget(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		remoteTargetUsage()
		return nil
	}
	if args[0] == "list" {
		if len(args) != 1 {
			return errors.New("remote target list accepts no arguments")
		}
		return runRemoteTargetList()
	}
	if args[0] == "remove" {
		if len(args) < 2 || len(args) > 3 || (len(args) == 3 && args[2] != "--yes") {
			return errors.New("remote target remove requires a Target name and optional --yes")
		}
		if err := remote.ValidateTargetName(args[1]); err != nil {
			return err
		}
		return runRemoteTargetRemove(args[1], len(args) == 3)
	}
	if len(args) != 2 {
		return errors.New("remote target requires an action and Target name")
	}
	if err := remote.ValidateTargetName(args[1]); err != nil {
		return err
	}
	switch args[0] {
	case "add":
		return runRemoteTargetAdd(args[1])
	case "verify":
		return runRemoteTargetVerify(args[1])
	default:
		return fmt.Errorf("unknown remote target command %q", args[0])
	}
}

func requireRemoteTargetRootTTY() error {
	if remoteTargetEffectiveUID() != 0 {
		return errors.New("Remote Target management requires root; run with sudo")
	}
	info, err := stdinStat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("Remote Target add requires an interactive TTY")
	}
	return nil
}

func runRemoteTargetAdd(name string) error {
	if err := requireRemoteTargetRootTTY(); err != nil {
		return err
	}
	store := newRemoteTargetStore(remoteTargetRegistryRoot, remoteTargetCredentialRoot)
	configPath, _ := store.ConfigPath(name)
	if _, err := os.Lstat(configPath); err == nil {
		return errors.New("Remote Target already exists; replacement is not supported")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	reader := bufio.NewReader(os.Stdin)
	read := func(label, fallback string) (string, error) {
		fmt.Fprint(os.Stderr, label)
		value, err := reader.ReadString('\n')
		if err != nil && len(value) == 0 {
			return "", err
		}
		value = strings.TrimSpace(value)
		if value == "" {
			value = fallback
		}
		return value, nil
	}
	host, err := read("Target host: ", "")
	if err != nil || host == "" {
		return errors.New("Target host is required")
	}
	portText, err := read("Target SSH port [22]: ", "22")
	if err != nil {
		return errors.New("read Target SSH port")
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return errors.New("Target SSH port is invalid")
	}
	user, err := read("Target SSH user [eva]: ", "eva")
	if err != nil {
		return errors.New("read Target SSH user")
	}
	method, err := read("Authentication method [password/public-key] [password]: ", "password")
	if err != nil || (method != "password" && method != "public-key") {
		return errors.New("Target authentication method is invalid")
	}
	credential := remote.TargetCredential{SchemaVersion: "v1"}
	identitySource := ""
	if method == "public-key" {
		identitySource, err = read("Target private identity file (0600): ", "")
		if err != nil || identitySource == "" {
			return errors.New("Target private identity file is required")
		}
		credential.IdentityFile = "id_ed25519"
		fmt.Fprint(os.Stderr, "Target sudo password: ")
		sudoPassword, readErr := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if readErr != nil || len(strings.TrimSpace(string(sudoPassword))) == 0 {
			return errors.New("Target sudo password is required")
		}
		credential.SudoPassword = string(sudoPassword)
	} else {
		fmt.Fprint(os.Stderr, "Target SSH password: ")
		sshPassword, readErr := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if readErr != nil || len(strings.TrimSpace(string(sshPassword))) == 0 {
			return errors.New("Target SSH password is required")
		}
		fmt.Fprint(os.Stderr, "Target sudo password [Enter to reuse SSH password]: ")
		sudoPassword, readErr := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if readErr != nil {
			return errors.New("read Target sudo password")
		}
		if len(sudoPassword) == 0 {
			sudoPassword = sshPassword
		}
		credential.SSHPassword = string(sshPassword)
		credential.SudoPassword = string(sudoPassword)
	}
	verifier := newRemoteTargetVerifier(store)
	hostKey, err := verifier.ScanHostKey(context.Background(), host, port)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\nTarget SSH host key\n  algorithm: %s\n  fingerprint: %s\n", hostKey.Algorithm, hostKey.Fingerprint)
	accepted, err := read("Accept this host key? [y/N]: ", "")
	if err != nil || strings.ToLower(accepted) != "y" {
		return errors.New("Target SSH host key was not accepted")
	}
	authMethod := "password"
	identityCommitted := false
	if method == "public-key" {
		authMethod = "public_key"
		if err := store.WriteIdentity(name, identitySource); err != nil {
			return err
		}
		defer func() {
			if !identityCommitted {
				store.RemoveNewCredentialDirectory(name)
			}
		}()
	}
	config := remote.TargetConfiguration{SchemaVersion: "v1", Name: name, Host: host, Port: port, User: user, Authentication: remote.TargetAuthentication{Method: authMethod, CredentialRef: name}, Sudo: remote.TargetAuthentication{Method: "password", CredentialRef: name}, HostKey: hostKey}
	connection, err := verifier.VerifyConfiguration(context.Background(), config, credential, 0)
	if err != nil {
		return err
	}
	defer connection.Cleanup()
	if err := store.Write(config, credential); err != nil {
		return err
	}
	identityCommitted = true
	fmt.Println("[OK] Target configuration saved")
	fmt.Println("[OK] Target credential saved")
	fmt.Printf("[INFO] target=%s\n", name)
	fmt.Printf("[INFO] Run: sudo eva remote target verify %s\n", name)
	return nil
}

func runRemoteTargetList() error {
	if remoteTargetEffectiveUID() != 0 {
		return errors.New("Remote Target management requires root; run with sudo")
	}
	listings, err := newRemoteTargetStore(remoteTargetRegistryRoot, remoteTargetCredentialRoot).List()
	if err != nil {
		return fmt.Errorf("list Remote Targets: %w", err)
	}
	if len(listings) == 0 {
		fmt.Println("No Remote Targets are registered.")
		fmt.Println("[INFO] Run: sudo eva remote target add NAME")
		return nil
	}
	writer := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "NAME\tHOST\tPORT\tUSER\tAUTH\tSTATUS")
	for _, listing := range listings {
		status := "ok"
		if listing.Err != nil {
			status = "invalid: " + listing.Err.Error()
		}
		config := listing.Config
		if config.Name == "" {
			fmt.Fprintf(writer, "%s\t-\t-\t-\t-\t%s\n", listing.Name, status)
			continue
		}
		fmt.Fprintf(writer, "%s\t%s\t%d\t%s\t%s\t%s\n", config.Name, config.Host, config.Port, config.User, config.Authentication.Method, status)
	}
	return writer.Flush()
}

func runRemoteTargetRemove(name string, yes bool) error {
	if remoteTargetEffectiveUID() != 0 {
		return errors.New("Remote Target management requires root; run with sudo")
	}
	store := newRemoteTargetStore(remoteTargetRegistryRoot, remoteTargetCredentialRoot)
	listings, err := store.List()
	if err != nil {
		return fmt.Errorf("list Remote Targets: %w", err)
	}
	description := ""
	for _, listing := range listings {
		if listing.Name != name {
			continue
		}
		description = "status=ok"
		if listing.Err != nil {
			description = "status=invalid"
		}
		if listing.Config.Name != "" {
			description = fmt.Sprintf("host=%s port=%d user=%s %s", listing.Config.Host, listing.Config.Port, listing.Config.User, description)
		}
	}
	if description == "" {
		// A credential left behind without its configuration is still removable.
		description = "configuration missing"
	}
	if !yes {
		info, err := stdinStat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return errors.New("eva remote target remove requires --yes when standard input is not a terminal")
		}
		fmt.Fprintf(os.Stderr, "Remove Remote Target %s (%s)? [y/N]: ", name, description)
		answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && len(answer) == 0 {
			return fmt.Errorf("read Remote Target removal confirmation: %w", err)
		}
		if answer = strings.TrimSpace(answer); !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
			return errors.New("Remote Target removal was not confirmed")
		}
	}
	if err := store.Remove(name); err != nil {
		return err
	}
	fmt.Printf("[OK] Remote Target removed: %s\n", name)
	return nil
}

func runRemoteTargetVerify(name string) error {
	if remoteTargetEffectiveUID() != 0 {
		return errors.New("Remote Target management requires root; run with sudo")
	}
	registryContext, err := remote.ResolveRegistryContext("", "", defaultRemoteBootstrapReceiptPath)
	if err != nil {
		return displayRemoteContextError(err)
	}
	selected, err := selectRelease("")
	if err != nil {
		return err
	}
	payload, err := remote.ResolvePayloadForPublish(selected.Resolved, registryContext.Registry, registryContext.Project)
	if err != nil {
		return fmt.Errorf("resolve Remote target payload for storage preflight: %w", err)
	}
	runtimeArtifact, err := remote.ResolveRuntimeArtifactForPublish(selected.Resolved, registryContext.Registry, registryContext.Project)
	if err != nil {
		return fmt.Errorf("resolve Remote Runtime artifact for storage preflight: %w", err)
	}
	requiredBytes, err := remote.TargetTransferSize(selected.Resolved.Root, runtimeArtifact.Directory, payload.Directory)
	if err != nil {
		return fmt.Errorf("calculate Remote Target storage requirement: %w", err)
	}
	store := newRemoteTargetStore(remoteTargetRegistryRoot, remoteTargetCredentialRoot)
	config, _, err := store.Load(name)
	if err != nil {
		return err
	}
	fmt.Printf("[INFO] target=%s host=%s user=%s\n", config.Name, config.Host, config.User)
	if err := newRemoteTargetVerifier(store).Verify(context.Background(), name, requiredBytes); err != nil {
		return err
	}
	fmt.Println("[OK] Target configuration")
	fmt.Println("[OK] Target credential")
	fmt.Println("[OK] SSH host key")
	fmt.Println("[OK] SSH authentication")
	fmt.Println("[OK] Target sudo authentication")
	fmt.Println("[OK] Target platform linux/amd64")
	fmt.Println("[OK] Target storage")
	fmt.Println("[OK] Target inbox parent")
	fmt.Println("[OK] Remote Target is ready")
	return nil
}

func remoteBootstrapUsage() {
	fmt.Println("Usage: eva remote bootstrap [--registry HOST[:PORT]] --yes [--external-harbor] [--protocol http|https] [--replace-registry]")
	fmt.Println("")
	fmt.Println("Configures the Remote Main Preparation Plane.")
}
func runRemoteBootstrap(args []string) error {
	for _, argument := range args {
		if argument == "help" || argument == "--help" || argument == "-h" {
			remoteBootstrapUsage()
			return nil
		}
	}
	flags := flag.NewFlagSet("remote bootstrap", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	registry := flags.String("registry", "", "repository registry")
	yes := flags.Bool("yes", false, "confirm Main Preparation Plane changes")
	external := flags.Bool("external-harbor", false, "use an existing external Harbor")
	protocol := flags.String("protocol", "", "Harbor protocol: http or https")
	replaceRegistry := flags.Bool("replace-registry", false, "replace the configured registry after validation")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("remote bootstrap does not accept a Release path")
	}
	service := newRemoteBootstrapService()
	if service.RequestCredential == nil {
		service.RequestCredential = func(receipt remote.HarborReceipt) (remote.HarborCredential, error) {
			if !term.IsTerminal(int(os.Stdin.Fd())) {
				return remote.HarborCredential{}, errors.New("Harbor publication credential is unavailable; run eva remote bootstrap from an interactive terminal to configure it")
			}
			return promptHarborCredential(receipt, os.Stdin, os.Stderr, func() (string, error) {
				password, err := term.ReadPassword(int(os.Stdin.Fd()))
				fmt.Fprintln(os.Stderr)
				return string(password), err
			})
		}
	}
	receipt, err := service.Bootstrap(context.Background(), remote.BootstrapOptions{Registry: *registry, Protocol: *protocol, Yes: *yes, ExternalHarbor: *external, ReplaceRegistry: *replaceRegistry, ReceiptPath: defaultRemoteBootstrapReceiptPath, Streams: remote.Streams{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}})
	if err != nil {
		return displayRemoteContextError(err)
	}
	fmt.Printf("[INFO] Harbor credential ready: registry=%s management=%s protocol=%s\n", receipt.Registry, receipt.ManagedBy, receipt.Protocol)
	fmt.Println("[OK] Remote Preparation Plane ready")
	fmt.Printf("[INFO] registry=%s project=%s\n", receipt.Registry, receipt.Project)
	return nil
}

func promptHarborCredential(receipt remote.HarborReceipt, input io.Reader, output io.Writer, password func() (string, error)) (remote.HarborCredential, error) {
	fmt.Fprintf(output, "Harbor 게시 계정이 필요합니다: %s (project=%s)\n", receipt.Registry, receipt.Project)
	fmt.Fprint(output, "Harbor 사용자 이름 [admin]: ")
	username, err := bufio.NewReader(input).ReadString('\n')
	if err != nil {
		return remote.HarborCredential{}, errors.New("Harbor credential input was cancelled")
	}
	username = strings.TrimSpace(username)
	if username == "" {
		username = "admin"
	}
	if strings.ContainsAny(username, "\r\n\x00") {
		return remote.HarborCredential{}, errors.New("Harbor username must be a single-line value")
	}
	fmt.Fprint(output, "Harbor 비밀번호 또는 robot token (숨김 입력): ")
	secret, err := password()
	if err != nil || secret == "" || strings.ContainsAny(secret, "\r\n\x00") {
		return remote.HarborCredential{}, errors.New("a nonempty single-line Harbor password or robot token is required")
	}
	return remote.HarborCredential{Username: username, Password: secret}, nil
}

func remotePrepareUsage() {
	fmt.Println("Usage: eva remote prepare [RELEASE_PATH] [--registry HOST[:PORT]]")
	fmt.Println("")
	fmt.Println("Prepares a verified original EVA Release for the Remote repository.")
	fmt.Println("Without RELEASE_PATH, uses the Current Release receipt, then a valid current directory.")
}

func remoteVerifyUsage() {
	fmt.Println("Usage: eva remote verify [RELEASE_PATH] [--registry HOST[:PORT]]")
	fmt.Println("")
	fmt.Println("Verifies local evidence for a completed Remote preparation.")
	fmt.Println("Without RELEASE_PATH, uses the Current Release receipt, then a valid current directory.")
}

func runRemotePrepare(args []string) error {
	for _, argument := range args {
		if argument == "help" || argument == "--help" || argument == "-h" {
			remotePrepareUsage()
			return nil
		}
	}
	normalizedArgs, err := normalizeRemotePrepareArgs(args)
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("remote prepare", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	registry := flags.String("registry", "", "repository registry")
	if err := flags.Parse(normalizedArgs); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected remote prepare arguments: %s", strings.Join(flags.Args(), " "))
	}
	registryContext, err := remote.ResolveRegistryContext(*registry, "", defaultRemoteBootstrapReceiptPath)
	if err != nil {
		return displayRemoteContextError(err)
	}
	releaseInput := ""
	if flags.NArg() == 1 {
		releaseInput = flags.Arg(0)
	}
	if release.IsArchiveInput(releaseInput) {
		return errors.New("remote prepare requires an original Release directory, not an Airgap Bundle archive")
	}
	selected, err := selectRelease(releaseInput)
	if err != nil {
		return err
	}
	resolved := selected.Resolved
	printSelectedRelease(resolved, selected.Source)
	credential, err := resolveRemoteAWSCredential(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("[INFO] repository=%s/%s\n", registryContext.Registry, registryContext.Project)
	_, err = newRemotePrepareService().Prepare(context.Background(), remote.PrepareOptions{Release: resolved, Registry: registryContext.Registry, Project: registryContext.Project, AWSCredential: credential, Streams: remote.Streams{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}})
	return err
}

func resolveRemoteAWSCredential(ctx context.Context) (remote.AWSCredential, error) {
	return resolvePreparationAWSCredential(ctx, "Remote")
}

func resolvePreparationAWSCredential(ctx context.Context, scope string) (remote.AWSCredential, error) {
	if credential, err := remote.LoadAWSCredential(defaultRemoteAWSCredentialPath); err == nil {
		fmt.Fprintf(os.Stderr, "[INFO] AWS credential found: source=%s region=%s\n", defaultRemoteAWSCredentialPath, credential.Region)
		fmt.Fprintln(os.Stderr, "[INFO] Validating AWS credential...")
		if err := validateRemoteAWSCredential(ctx, credential); err == nil {
			fmt.Fprintln(os.Stderr, "[OK] AWS credential validated")
			return credential, nil
		}
	}
	info, err := stdinStat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return remote.AWSCredential{}, fmt.Errorf("AWS credential is required for %s preparation. No usable credential was found at: %s. Run from an interactive terminal to configure it, or provision the file through the approved secret-management process. %s preparation was not started.", scope, defaultRemoteAWSCredentialPath, scope)
	}
	fmt.Fprintf(os.Stderr, "AWS credential is required for %s preparation.\n", scope)
	fmt.Fprintf(os.Stderr, "No usable AWS credential was found at: %s\n", defaultRemoteAWSCredentialPath)
	credential, err := requestPreparationAWSCredential()
	if err != nil {
		return remote.AWSCredential{}, err
	}
	fmt.Fprintln(os.Stderr, "Validating AWS credential...")
	if err := validateRemoteAWSCredential(ctx, credential); err != nil {
		return remote.AWSCredential{}, errors.New("AWS credential validation failed")
	}
	if err := remote.WriteAWSCredential(defaultRemoteAWSCredentialPath, credential); err != nil {
		return remote.AWSCredential{}, err
	}
	fmt.Fprintln(os.Stderr, "[OK] AWS credential validated")
	fmt.Fprintln(os.Stderr, "[OK] Credential saved securely")
	return credential, nil
}

func normalizeRemotePrepareArgs(args []string) ([]string, error) {
	return normalizeRemoteRepositoryArgs(args, "prepare")
}

func runRemoteVerify(args []string) error {
	for _, argument := range args {
		if argument == "help" || argument == "--help" || argument == "-h" {
			remoteVerifyUsage()
			return nil
		}
	}
	normalizedArgs, err := normalizeRemoteRepositoryArgs(args, "verify")
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("remote verify", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	registry := flags.String("registry", "", "repository registry")
	if err := flags.Parse(normalizedArgs); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected remote verify arguments: %s", strings.Join(flags.Args(), " "))
	}
	registryContext, err := remote.ResolveRegistryContext(*registry, "", defaultRemoteBootstrapReceiptPath)
	if err != nil {
		return displayRemoteContextError(err)
	}
	releaseInput := ""
	if flags.NArg() == 1 {
		releaseInput = flags.Arg(0)
	}
	if release.IsArchiveInput(releaseInput) {
		return errors.New("remote verify requires an original Release directory, not an Airgap Bundle archive")
	}
	selected, err := selectRelease(releaseInput)
	if err != nil {
		return err
	}
	resolved := selected.Resolved
	printSelectedRelease(resolved, selected.Source)
	fmt.Printf("[INFO] repository=%s/%s\n", registryContext.Registry, registryContext.Project)
	result, err := newRemoteVerifyService().Verify(remote.VerifyOptions{Release: resolved, Registry: registryContext.Registry, Project: registryContext.Project})
	if err != nil {
		return err
	}
	fmt.Println("[OK] Remote preparation verified")
	fmt.Printf("[INFO] release=%s\n", result.ReleaseVersion)
	fmt.Printf("[INFO] repository=%s/%s\n", result.Registry, result.Project)
	fmt.Printf("[INFO] manifest=%s\n", result.ManifestPath)
	remote.PrintPublishedRepositoryArtifacts(os.Stdout, result.Artifacts)
	return nil
}

func normalizeRemoteRepositoryArgs(args []string, command string) ([]string, error) {
	flags, positionals := make([]string, 0, len(args)), make([]string, 0, 1)
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--" {
			positionals = append(positionals, args[index+1:]...)
			break
		}
		if !strings.HasPrefix(argument, "-") {
			positionals = append(positionals, argument)
			continue
		}
		if argument == "--registry" {
			if index+1 == len(args) {
				return nil, errors.New("--registry requires a value")
			}
			flags = append(flags, argument, args[index+1])
			index++
			continue
		}
		if strings.HasPrefix(argument, "--registry=") {
			flags = append(flags, argument)
			continue
		}
		return nil, fmt.Errorf("unknown remote %s option %q", command, argument)
	}
	if len(positionals) > 1 {
		return nil, fmt.Errorf("unexpected remote %s arguments: %s", command, strings.Join(positionals, " "))
	}
	return append(flags, positionals...), nil
}

func remotePublishUsage() {
	fmt.Println("Usage: eva remote publish [RELEASE_PATH] [--registry HOST[:PORT]] --target TARGET")
	fmt.Println("")
	fmt.Println("TARGET is a managed Target name. Direct USER@HOST remains compatible for existing key/passwordless transport.")
	fmt.Println("Without RELEASE_PATH, uses the Current Release receipt, then a valid current directory.")
}

func runRemotePublish(args []string) error {
	for _, argument := range args {
		if argument == "help" || argument == "--help" || argument == "-h" {
			remotePublishUsage()
			return nil
		}
	}
	normalizedArgs, err := normalizeRemotePublishArgs(args)
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("remote publish", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	var targets stringList
	flags.Var(&targets, "target", "managed Remote Target name (exactly one) or compatible USER@HOST")
	registry := flags.String("registry", "", "repository registry")
	if err := flags.Parse(normalizedArgs); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected remote publish arguments: %s", strings.Join(flags.Args(), " "))
	}
	registryContext, err := remote.ResolveRegistryContext(*registry, "", defaultRemoteBootstrapReceiptPath)
	if err != nil {
		return displayRemoteContextError(err)
	}
	releaseInput := ""
	if flags.NArg() == 1 {
		releaseInput = flags.Arg(0)
	}
	if release.IsArchiveInput(releaseInput) {
		return errors.New("remote publish requires an original Release directory, not an Airgap Bundle archive")
	}
	selected, err := selectRelease(releaseInput)
	if err != nil {
		return err
	}
	resolved := selected.Resolved
	printSelectedRelease(resolved, selected.Source)
	fmt.Printf("[INFO] repository=%s/%s\n", registryContext.Registry, registryContext.Project)
	result, publishErr := newRemoteService().PublishWithResult(remote.PublishOptions{
		Release:  resolved,
		Targets:  targets,
		Registry: registryContext.Registry,
		Project:  registryContext.Project,
		Streams:  remote.Streams{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr},
	})
	for _, target := range result.Targets {
		if target.Err != nil {
			fmt.Printf("[ERROR] target=%s %v\n", target.Target, target.Err)
		} else {
			fmt.Printf("[OK] target=%s release=%s\n", target.Target, target.ReleaseVersion)
		}
	}
	if result.Total > 0 {
		fmt.Printf("[INFO] succeeded=%d failed=%d total=%d\n", result.Succeeded, result.Failed, result.Total)
	}
	var preflightErr remote.ManagedTargetPreflightError
	if errors.As(publishErr, &preflightErr) {
		return &displayedError{message: fmt.Sprintf("[ERROR] %s\n[INFO] No Release files were transferred", preflightErr.Error())}
	}
	return publishErr
}

func displayRemoteContextError(err error) error {
	var conflict *remote.RegistryConflictError
	if !errors.As(err, &conflict) {
		return err
	}
	return &displayedError{message: fmt.Sprintf("[ERROR] %s\n[INFO] configured=%s/%s\n[INFO] requested=%s/%s\n[INFO] change it with: eva remote bootstrap --registry %s --replace-registry --yes", conflict.Error(), conflict.ConfiguredRegistry, conflict.ConfiguredProject, conflict.RequestedRegistry, conflict.RequestedProject, conflict.RequestedRegistry)}
}

func normalizeRemotePublishArgs(args []string) ([]string, error) {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, 1)
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--" {
			positionals = append(positionals, args[index+1:]...)
			break
		}
		if !strings.HasPrefix(argument, "-") {
			positionals = append(positionals, argument)
			continue
		}
		if argument == "--target" || argument == "--registry" {
			if index+1 == len(args) {
				return nil, fmt.Errorf("%s requires a value", argument)
			}
			flags = append(flags, argument, args[index+1])
			index++
			continue
		}
		if strings.HasPrefix(argument, "--target=") || strings.HasPrefix(argument, "--registry=") {
			flags = append(flags, argument)
			continue
		}
		return nil, fmt.Errorf("unknown remote publish option %q", argument)
	}
	if len(positionals) > 1 {
		return nil, fmt.Errorf("unexpected remote publish arguments: %s", strings.Join(positionals, " "))
	}
	return append(flags, positionals...), nil
}

func runWorkspace(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		workspaceUsage()
		return nil
	}

	command := args[0]
	flags := flag.NewFlagSet("workspace "+command, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	siteID := flags.String("site", "", "site identifier")
	root := flags.String("workspace", "", "workspace path")
	configFile := flags.String("config", "", "single installer YAML file (0600)")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}

	if command != "validate" && command != "show" && command != "ansible-vars" && command != "env" {
		return fmt.Errorf("unknown workspace command %q", command)
	}
	if *configFile != "" && command == "validate" {
		if *root != "" {
			return errors.New("use either --config or --workspace, not both")
		}
		input, err := workspace.LoadInstaller(*configFile, *siteID)
		if err != nil {
			return err
		}
		fmt.Printf("installer config is valid (site=%s, mode=%s)\n", input.Site.ID, input.Repository.Mode)
		return nil
	}
	resolved, err := workspace.Resolve(workspace.Options{SiteID: *siteID, Workspace: *root, ConfigFile: *configFile, CacheRoot: userWorkspaceCacheRoot()})
	if err != nil {
		return err
	}

	switch command {
	case "validate":
		fmt.Printf("workspace is valid: %s (site=%s, mode=%s)\n", resolved.Root, resolved.SiteID, resolved.Config.Repository.Mode)
	case "show":
		printWorkspace(resolved)
	case "ansible-vars":
		for _, value := range resolved.AnsibleExtraVars() {
			fmt.Printf("-e %s\n", value)
		}
	case "env":
		environment := resolved.Environment()
		fmt.Printf("EVA_SITE_ID=%s\n", environment["EVA_SITE_ID"])
		fmt.Printf("EVA_WORKSPACE_ROOT=%s\n", environment["EVA_WORKSPACE_ROOT"])
	default:
		return fmt.Errorf("unknown workspace command %q", command)
	}
	return nil
}

func workspaceUsage() {
	fmt.Println("Usage: eva workspace <validate|show|ansible-vars|env> [--config FILE | --site ID | --workspace PATH]")
	fmt.Println("")
	fmt.Println("--site selects /etc/eva/sites/<site-id> when --workspace is not set.")
	fmt.Println("An external --workspace must contain site-values/site.yaml.")
	fmt.Println("--config validates one installer YAML; validate writes nothing, other commands generate a private Workspace.")
}

func runRelease(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		releaseUsage()
		return nil
	}

	command := args[0]
	if command == "prune" {
		return runReleasePrune(args[1:], os.Stdout)
	}
	flags := flag.NewFlagSet("release "+command, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	input := flags.String("release", "", "release directory or release.yaml path")
	installRoot := flags.String("install-root", "", "prepared Release installation directory")
	bundle := flags.String("bundle", "", "Airgap Bundle path")
	artifactRoot := flags.String("artifact-root", release.DefaultArtifactRoot, "Airgap artifact cache directory")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if command == "import-airgap" {
		if flags.NArg() != 0 || *input != "" || *installRoot != "" {
			return errors.New("release import-airgap requires --bundle PATH and does not accept release positional arguments")
		}
		if *bundle == "" {
			return errors.New("release import-airgap requires --bundle PATH")
		}
		resolved, err := release.ImportAirgapBundle(*bundle, *artifactRoot)
		if err != nil {
			return err
		}
		fmt.Printf("Airgap Bundle imported: %s (version=%s)\n", resolved.Root, resolved.Metadata.Version)
		return nil
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected release arguments: %s", strings.Join(flags.Args(), " "))
	}
	if flags.NArg() == 1 {
		if *input != "" {
			return errors.New("use either --release or one release path argument, not both")
		}
		*input = flags.Arg(0)
	}
	if command != "prepare" && *installRoot != "" {
		return errors.New("--install-root is only supported by release prepare")
	}
	if *bundle != "" || *artifactRoot != release.DefaultArtifactRoot {
		return errors.New("--bundle and --artifact-root are only supported by release import-airgap")
	}

	resolved, err := release.Resolve(*input)
	if err != nil {
		return err
	}
	switch command {
	case "validate":
		fmt.Printf("release is valid: %s (version=%s, platform=%s/%s)\n", resolved.Root, resolved.Metadata.Version, resolved.Metadata.Platform.OS, resolved.Metadata.Platform.Arch)
	case "env":
		environment := releaseEnvironment(resolved)
		for _, name := range []string{"RELEASE_DIR", "RELEASE_VERSION", "RELEASE_ROOT"} {
			fmt.Printf("export %s=%s\n", name, strconv.Quote(environment[name]))
		}
	case "show":
		fmt.Printf("release: %s\n", resolved.Root)
		fmt.Printf("metadata: %s\n", resolved.MetadataPath)
		fmt.Printf("version: %s\n", resolved.Metadata.Version)
		fmt.Printf("platform: %s/%s\n", resolved.Metadata.Platform.OS, resolved.Metadata.Platform.Arch)
		for _, artifact := range resolved.Metadata.Artifacts {
			fmt.Printf("artifact: %s (%s)\n", artifact.Name, artifact.File)
		}
		if resolved.Prepared {
			fmt.Println("prepared: true")
		}
	case "prepare":
		prepared, err := release.Prepare(resolved, *installRoot)
		if err != nil {
			return err
		}
		fmt.Printf("release prepared: %s (version=%s)\n", prepared.Root, prepared.Metadata.Version)
	default:
		return fmt.Errorf("unknown release command %q", command)
	}
	return nil
}

func releaseUsage() {
	fmt.Println("Usage: eva release <validate|show|prepare|env> [--release PATH | PATH]")
	fmt.Println("       eva release import-airgap --bundle PATH [--artifact-root PATH]")
	fmt.Println("       sudo eva release prune [--keep N] [--yes]")
	fmt.Println("")
	fmt.Println("release prepare extracts a verified local Release into /opt/eva/releases/<version>.")
	fmt.Println("release prune lists (or with --yes deletes) old per-version Release and Remote payload directories,")
	fmt.Println("keeping the current release, versions used by the latest/last succeeded/planned operations, and the newest N.")
	fmt.Println("Release tag and S3 resolution are not implemented yet.")
}

func releaseEnvironment(resolved release.Resolved) map[string]string {
	preparedRoot := filepath.Join(release.DefaultInstallRoot, resolved.Metadata.Version)
	if resolved.Prepared {
		preparedRoot = resolved.Root
	}
	return map[string]string{
		"RELEASE_DIR":     resolved.Root,
		"RELEASE_VERSION": resolved.Metadata.Version,
		"RELEASE_ROOT":    preparedRoot,
	}
}

func runInstall(args []string) error {
	if len(args) != 0 && args[0] == "configure" {
		return runInstallConfigureCommand(args[1:])
	}
	return runInstallMode(args, false)
}

func runInstallMode(args []string, gpuOnly bool) error {
	normalizedArgs, err := normalizeInstallArgs(args)
	if err != nil {
		return err
	}
	commandName := "install"
	if gpuOnly {
		commandName = "preflight gpu"
	}
	flags := flag.NewFlagSet(commandName, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	siteID, workspaceRoot := new(string), new(string)
	if !gpuOnly {
		siteID = flags.String("site", "", "site identifier")
		workspaceRoot = flags.String("workspace", "", "workspace path")
	}
	configHelp := "single installer YAML file (0600)"
	if gpuOnly {
		configHelp += "; explicitly selects configured hosts instead of the current server"
	}
	configFile := flags.String("config", "", configHelp)
	releaseInput := flags.String("release", "", "release directory or release.yaml path")
	installRoot := flags.String("install-root", release.DefaultInstallRoot, "prepared Release installation directory")
	artifactRoot := flags.String("artifact-root", release.DefaultArtifactRoot, "Airgap artifact cache directory")
	stateRoot := flags.String("state-root", userStateRoot(), "operation state directory")
	logRoot := flags.String("log-root", userLogRoot(), "operation log directory")
	runtimeRoot := flags.String("runtime-root", runtime.DefaultRoot, "managed runtime directory")
	yesHelp := "confirm target changes without a prompt"
	if gpuOnly {
		yesHelp = "optional; GPU preflight applies required changes without an extra confirmation"
	}
	yes := flags.Bool("yes", false, yesHelp)
	var components stringList
	componentHelp := "enabled component to install (repeatable; use all for every enabled component)"
	if gpuOnly {
		componentHelp = "enabled Agent or Vision component whose targets to preflight (repeatable)"
	}
	flags.Var(&components, "component", componentHelp)
	var charts, values, sets stringList
	if !gpuOnly {
		flags.Var(&charts, "chart", "IAM, App, Agent, or Vision chart override in COMPONENT=PATH form")
		flags.Var(&values, "values", "IAM, App, Agent, or Vision values override in COMPONENT=PATH form")
		flags.Var(&sets, "set", "IAM, App, Agent, or Vision Helm override in COMPONENT:KEY=VALUE form")
	}
	if err := flags.Parse(normalizedArgs); err != nil {
		if gpuOnly && errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected install arguments: %s", strings.Join(flags.Args(), " "))
	}
	if flags.NArg() == 1 {
		if *releaseInput != "" {
			return errors.New("use either --release or one release path argument, not both")
		}
		*releaseInput = flags.Arg(0)
	}

	if gpuOnly && *configFile == "" {
		if len(components) != 0 {
			return errors.New("--component for GPU preflight requires --config FILE; a bare preflight checks the current server's GPU layout")
		}
		return runCurrentHostGPUPreflight(currentHostGPUOptions{
			Release: *releaseInput, InstallRoot: *installRoot, ArtifactRoot: *artifactRoot,
			RuntimeRoot: *runtimeRoot, StateRoot: *stateRoot, LogRoot: *logRoot,
		})
	}
	workspaceInput := workspace.Options{SiteID: *siteID, Workspace: *workspaceRoot, ConfigFile: *configFile, CacheRoot: userWorkspaceCacheRoot()}
	workspaceResolved, err := workspace.Resolve(workspaceInput)
	if err != nil {
		return err
	}
	if workspaceResolved.Config.ManagedCluster() {
		if gpuOnly {
			return errors.New("Cloud worker GPU/MIG configuration is managed by the provider; eva install validates Kubernetes GPU resources")
		}
		if os.Geteuid() == 0 && os.Getenv("SUDO_USER") != "" {
			return errors.New("run Cloud installation without sudo as the kubeconfig owner")
		}
		if *releaseInput == "" {
			*releaseInput = workspaceResolved.Config.Deployment.Release
		}
		flags.VisitAll(func(f *flag.Flag) {
			if f.Name == "install-root" && f.Value.String() == release.DefaultInstallRoot {
				home, _ := os.UserHomeDir()
				*installRoot = filepath.Join(home, ".local/share/eva/releases")
			}
		})
	}
	workspaceResolved, err = workspaceResolved.SelectComponents(components)
	if err != nil {
		return err
	}
	overrides, err := fieldoverride.Parse(charts, values, sets, workspaceResolved.Config.Components)
	if err != nil {
		return err
	}
	if gpuOnly && !overrides.Empty() {
		return errors.New("eva preflight gpu does not accept Helm overrides")
	}
	var releaseResolved release.Resolved
	var releaseSource release.SelectionSource
	if release.IsArchiveInput(*releaseInput) {
		releaseResolved, err = release.ImportAirgapBundle(*releaseInput, *artifactRoot)
	} else {
		selected, selectErr := selectRelease(*releaseInput)
		if selectErr != nil {
			return selectErr
		}
		releaseResolved, releaseSource = selected.Resolved, selected.Source
	}
	if err != nil {
		return err
	}
	if releaseSource != "" {
		printSelectedRelease(releaseResolved, releaseSource)
	}
	draft := plan.BuildWithOverrides(workspaceResolved, releaseResolved, overrides, time.Now())
	if gpuOnly {
		draft, err = plan.GPUPreflight(draft)
		if err != nil {
			return err
		}
	}
	if draft.ExecutionMode == remote.InstallerExecutionMode && !overrides.Empty() {
		return errors.New("Remote controller installation uses targets.<name>.values in the installer config; CLI chart/values/set overrides are not supported for this execution mode")
	}
	printInstallSummary(draft)
	if !gpuOnly && !*yes {
		if err := confirmInstall(draft); err != nil {
			return err
		}
	}
	if draft.ExecutionMode == remote.InstallerExecutionMode {
		draft.TargetInstallArgs = []string{"--install-root", *installRoot, "--artifact-root", *artifactRoot, "--runtime-root", *runtimeRoot}
		record, err := operation.Create(*stateRoot, draft, time.Now())
		if err != nil {
			return err
		}
		completed, err := executeRemoteOperation(record, draft, *stateRoot, *logRoot)
		printOperation(completed)
		return err
	}
	if err := ensureInstallRuntimeForRepository(*runtimeRoot, releaseResolved, workspaceResolved.Config.Repository.Mode, workspaceResolved.Config.Repository.Registry, workspaceResolved.Config.Repository.Project); err != nil {
		return err
	}
	remoteCacheRoot, err := materializedRemoteCache(releaseResolved, workspaceResolved)
	if err != nil {
		return fmt.Errorf("materialize Remote Target payload: %w", err)
	}
	if !releaseResolved.Prepared {
		prepared, err := release.Prepare(releaseResolved, *installRoot)
		if err != nil {
			return err
		}
		releaseResolved, err = release.Resolve(prepared.Root)
		if err != nil {
			return err
		}
		fmt.Printf("release prepared: %s\n", prepared.Root)
	}
	now := time.Now()
	document := plan.BuildWithOverrides(workspaceResolved, releaseResolved, overrides, now)
	if gpuOnly {
		document, err = plan.GPUPreflight(document)
		if err != nil {
			return err
		}
	}
	if remoteCacheRoot != "" {
		document.AnsibleExtraVars = append(document.AnsibleExtraVars,
			"eva_cache_root="+remoteCacheRoot,
			"eva_agent_cache_root="+remoteCacheRoot,
		)
	}
	record, err := operation.Create(*stateRoot, document, now)
	if err != nil {
		return err
	}
	completed, err := apply.Execute(apply.Options{
		StateRoot: *stateRoot, LogRoot: *logRoot, RuntimeRoot: *runtimeRoot,
		ArgoCDReceiptRoot: argoCDReceiptRoot(document),
		BeforeStep:        requireLocalHarborForStep,
		AfterPrecondition: requireNoArgoCDTracking, Stdout: os.Stdout, Stderr: os.Stderr,
	}, record)
	printOperation(completed)
	if !gpuOnly {
		printCompletedAccess(completed, *stateRoot, *runtimeRoot)
	}
	return err
}

// materializedRemoteCache provides the existing offline cache contract only
// for Remote repository installs. Online and Local modes retain their current
// release and Airgap supply paths without touching Remote Target storage.
func materializedRemoteCache(releaseResolved release.Resolved, workspaceResolved workspace.Resolved) (string, error) {
	mode := strings.ToLower(workspaceResolved.Config.Repository.Mode)
	if mode != "remote" && mode != "remote_repository" {
		return "", nil
	}
	return materializeRemotePayload(
		releaseResolved,
		workspaceResolved.Config.Repository.Registry,
		workspaceResolved.Config.Repository.Project,
		"",
		os.Stdout,
	)
}

func ensureInstallRuntime(root string, releaseResolved release.Resolved, repositoryMode string) error {
	return ensureInstallRuntimeForRepository(root, releaseResolved, repositoryMode, "", "")
}

func ensureInstallRuntimeForRepository(root string, releaseResolved release.Resolved, repositoryMode, registry, project string) error {
	if _, err := runtime.Resolve(root); err == nil {
		return nil
	} else if !offlineRepositoryMode(repositoryMode) {
		return err
	} else if strings.EqualFold(repositoryMode, "remote") || strings.EqualFold(repositoryMode, "remote_repository") {
		if _, statErr := os.Lstat(root); statErr == nil {
			return fmt.Errorf("existing Remote managed Runtime is invalid; refusing to overwrite it: %w", err)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("inspect existing Remote managed Runtime: %w", statErr)
		}
		installed, bootstrapErr := bootstrapRemoteRuntime(releaseResolved, registry, project, root)
		if bootstrapErr != nil {
			return bootstrapErr
		}
		fmt.Printf("runtime bootstrapped: %s (version=%s)\n", installed.Root, installed.Descriptor.Version)
		return nil
	}
	if releaseResolved.Prepared {
		return errors.New("local install needs eva-offline from the original Release or Airgap Bundle when the managed Runtime is absent")
	}
	offlinePayload, err := releaseResolved.ArtifactPath("eva-offline")
	if err != nil {
		return fmt.Errorf("local install requires an eva-offline artifact: %w", err)
	}
	installed, err := runtime.BootstrapOffline(offlinePayload, root)
	if err != nil {
		return err
	}
	fmt.Printf("runtime bootstrapped: %s (version=%s)\n", installed.Root, installed.Descriptor.Version)
	return nil
}

func offlineRepositoryMode(repositoryMode string) bool {
	return strings.EqualFold(repositoryMode, "remote") ||
		strings.EqualFold(repositoryMode, "local") ||
		strings.EqualFold(repositoryMode, "remote_repository") ||
		strings.EqualFold(repositoryMode, "local_repository")
}

func normalizeInstallArgs(args []string) ([]string, error) {
	return normalizeCommandArgs(args, map[string]bool{
		"--site": true, "--workspace": true, "--config": true, "--release": true, "--install-root": true,
		"--artifact-root": true, "--state-root": true, "--log-root": true, "--runtime-root": true,
		"--component": true,
		"--chart":     true, "--values": true, "--set": true,
	}, "install")
}

func normalizePlanArgs(args []string) ([]string, error) {
	return normalizeCommandArgs(args, map[string]bool{
		"--site": true, "--workspace": true, "--config": true, "--release": true, "--output": true,
		"--state-root": true, "--component": true, "--chart": true, "--values": true, "--set": true,
	}, "plan")
}

func normalizeCommandArgs(args []string, valueFlags map[string]bool, command string) ([]string, error) {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, 1)
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--" {
			positionals = append(positionals, args[index+1:]...)
			break
		}
		if !strings.HasPrefix(argument, "-") {
			positionals = append(positionals, argument)
			continue
		}
		flags = append(flags, argument)
		if valueFlags[argument] {
			if index+1 == len(args) {
				return nil, fmt.Errorf("%s requires a value", argument)
			}
			index++
			flags = append(flags, args[index])
		}
	}
	if len(positionals) > 1 {
		return nil, fmt.Errorf("unexpected %s arguments: %s", command, strings.Join(positionals, " "))
	}
	return append(flags, positionals...), nil
}

func printInstallSummary(document plan.Document) {
	components := make([]string, 0, len(document.Steps))
	for _, step := range document.Steps {
		components = append(components, step.Component)
	}
	label := "install plan"
	if document.GPUPreflightOnly {
		label = "GPU preflight plan"
	}
	fmt.Printf("%s: site=%s release=%s components=%s\n", label, document.SiteID, document.ReleaseVersion, strings.Join(components, ","))
	for _, message := range overrideMessages(document) {
		fmt.Println(message)
	}
}

func confirmInstall(document plan.Document) error {
	info, err := stdinStat()
	if err != nil {
		return fmt.Errorf("inspect terminal for install confirmation: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("eva install requires --yes when standard input is not a terminal")
	}
	action := "Install release"
	if document.GPUPreflightOnly {
		action = "Run GPU preflight using release"
	}
	fmt.Fprintf(os.Stderr, "%s %s for site %s? [y/N]: ", action, document.ReleaseVersion, document.SiteID)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(answer) == 0 {
		return fmt.Errorf("read install confirmation: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(answer), "y") || strings.EqualFold(strings.TrimSpace(answer), "yes") {
		return nil
	}
	return errors.New("install cancelled")
}

func runPlan(args []string) error {
	normalizedArgs, err := normalizePlanArgs(args)
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	siteID := flags.String("site", "", "site identifier")
	root := flags.String("workspace", "", "workspace path")
	configFile := flags.String("config", "", "single installer YAML file (0600)")
	releaseInput := flags.String("release", "", "release directory or release.yaml path")
	output := flags.String("output", "", "write the plan to this path")
	save := flags.Bool("save", false, "save the plan as an operation")
	stateRoot := flags.String("state-root", userStateRoot(), "operation state directory")
	var components stringList
	flags.Var(&components, "component", "enabled component to plan (repeatable; use all for every enabled component)")
	var charts, values, sets stringList
	flags.Var(&charts, "chart", "IAM, App, Agent, or Vision chart override in COMPONENT=PATH form")
	flags.Var(&values, "values", "IAM, App, Agent, or Vision values override in COMPONENT=PATH form")
	flags.Var(&sets, "set", "IAM, App, Agent, or Vision Helm override in COMPONENT:KEY=VALUE form")
	if err := flags.Parse(normalizedArgs); err != nil {
		return err
	}
	if *save && *output != "" {
		return errors.New("use either --output or --save, not both")
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected plan arguments: %s", strings.Join(flags.Args(), " "))
	}
	if flags.NArg() == 1 {
		if *releaseInput != "" {
			return errors.New("use either --release or one release path argument, not both")
		}
		*releaseInput = flags.Arg(0)
	}

	workspaceResolved, err := workspace.Resolve(workspace.Options{SiteID: *siteID, Workspace: *root, ConfigFile: *configFile, CacheRoot: userWorkspaceCacheRoot()})
	if err != nil {
		return err
	}
	workspaceResolved, err = workspaceResolved.SelectComponents(components)
	if err != nil {
		return err
	}
	overrides, err := fieldoverride.Parse(charts, values, sets, workspaceResolved.Config.Components)
	if err != nil {
		return err
	}
	releaseResolved, err := release.Resolve(*releaseInput)
	if err != nil {
		return err
	}
	now := time.Now()
	document := plan.BuildWithOverrides(workspaceResolved, releaseResolved, overrides, now)
	if document.ExecutionMode == remote.InstallerExecutionMode && !overrides.Empty() {
		return errors.New("Remote controller installation uses targets.<name>.values in the installer config; CLI chart/values/set overrides are not supported for this execution mode")
	}
	if len(document.Overrides) > 0 && !*save {
		for _, message := range overrideMessages(document) {
			fmt.Fprintln(os.Stderr, message)
		}
	}
	if *save {
		record, err := operation.Create(*stateRoot, document, now)
		if err != nil {
			return err
		}
		fmt.Printf("operation created: %s\n", record.ID)
		fmt.Printf("status: %s\n", record.Status)
		fmt.Printf("plan: %s\n", record.PlanPath)
		return nil
	}
	contents, err := plan.Marshal(document)
	if err != nil {
		return err
	}
	if *output == "" {
		fmt.Print(string(contents))
		return nil
	}
	if err := plan.Write(*output, contents); err != nil {
		return err
	}
	fmt.Printf("plan written: %s\n", *output)
	return nil
}

func runStatus(args []string) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	stateRoot := flags.String("state-root", userStateRoot(), "operation state directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected status arguments: %s", strings.Join(flags.Args(), " "))
	}

	var (
		record operation.Record
		err    error
	)
	if flags.NArg() == 0 {
		record, err = operation.Latest(*stateRoot)
	} else {
		record, err = operation.Load(*stateRoot, flags.Arg(0))
	}
	if err != nil {
		return err
	}
	printOperation(record)
	return nil
}

func runCheck(args []string) error {
	flags := flag.NewFlagSet("check", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	verbose := flags.Bool("verbose", false, "show details for unhealthy EVA components")
	stateRoot := flags.String("state-root", userStateRoot(), "operation state directory")
	runtimeRoot := flags.String("runtime-root", runtime.DefaultRoot, "managed runtime directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected check arguments: %s", strings.Join(flags.Args(), " "))
	}

	resolvedRuntime, runtimeErr := runtime.Resolve(*runtimeRoot)
	input := health.Input{RuntimeError: runtimeErr}
	var installedPlan plan.Document
	if runtimeErr == nil {
		input.RuntimeVersion = resolvedRuntime.Descriptor.Version
	}
	record, operationErr := operation.Latest(*stateRoot)
	if operationErr != nil {
		input.OperationError = operationErr
	} else {
		input.OperationState = record.Status
		document, err := operation.LoadPlan(*stateRoot, record)
		if err != nil {
			input.OperationError = err
		} else {
			if document.ExecutionMode == remote.InstallerExecutionMode {
				checkErr := checkRemoteOperation(document, *verbose)
				fmt.Printf("[INFO] Operation %s\n", record.Status)
				if checkErr == nil && record.Status != operation.Succeeded {
					return errors.New("latest Remote installation operation did not succeed")
				}
				return checkErr
			}
			input.Components = checkComponents(document)
			input.ManagedCluster = document.Environment["KUBECONFIG"] != ""
			installedPlan = document
		}
	}

	report := health.Check(input, checkPlanRunner(resolvedRuntime, runtimeErr == nil, installedPlan))
	printCheck(report, *verbose)
	access.Print(os.Stdout, access.Discover(installedPlan, access.Options{
		Run: checkPlanRunner(resolvedRuntime, runtimeErr == nil, installedPlan), PreferLive: true,
		HarborReceiptPath: defaultRemoteBootstrapReceiptPath,
	}))
	if !report.Healthy {
		fmt.Fprintln(os.Stderr, "\nRun:")
		fmt.Fprintln(os.Stderr, "  sudo eva check --verbose")
		fmt.Fprintln(os.Stderr, "  sudo eva status")
		return &displayedError{message: "EVA installation check failed."}
	}
	return nil
}

func checkComponents(document plan.Document) []health.Component {
	namespaces := map[string]string{
		"iam":    "eva-iam",
		"agent":  "eva-agent",
		"vision": "eva-vision",
		"app":    "eva-app",
		"dock":   "eva-dock",
		"n8n":    "n8n",
	}
	components := make([]health.Component, 0, len(document.Steps))
	for _, step := range document.Steps {
		namespace, ok := namespaces[step.Component]
		if ok {
			components = append(components, health.Component{Name: step.Component, Namespace: namespace})
		}
	}
	return components
}

func checkRunner(resolved runtime.Resolved, hasRuntime bool) health.Runner {
	return checkPlanRunner(resolved, hasRuntime, plan.Document{})
}

func checkPlanRunner(resolved runtime.Resolved, hasRuntime bool, document plan.Document) health.Runner {
	return func(name string, args ...string) health.CommandResult {
		path := name
		environment := os.Environ()
		if kubeconfig := document.Environment["KUBECONFIG"]; kubeconfig != "" {
			filtered := make([]string, 0, len(environment)+1)
			for _, entry := range environment {
				if !strings.HasPrefix(entry, "KUBECONFIG=") {
					filtered = append(filtered, entry)
				}
			}
			environment = append(filtered, "KUBECONFIG="+kubeconfig)
		}
		if name == "kubectl" {
			if !hasRuntime {
				return health.CommandResult{Err: errors.New("managed Runtime is unavailable")}
			}
			toolPath, err := resolved.ToolPath("kubectl")
			if err != nil {
				return health.CommandResult{Err: err}
			}
			path = toolPath
			environment = runtimeEnvironment(environment, resolved)
		}
		command := exec.Command(path, args...)
		command.Env = environment
		output, err := command.CombinedOutput()
		return health.CommandResult{Output: string(output), Err: err}
	}
}

func printCheck(report health.Report, verbose bool) {
	fmt.Println("EVA installation check")
	for _, entry := range report.Entries {
		status := "OK"
		if !entry.Healthy {
			status = "ERROR"
		}
		fmt.Printf("[%s] %-12s %s\n", status, entry.Name, entry.Detail)
	}
	if report.Healthy {
		fmt.Println("\n[OK] EVA installation is healthy")
		return
	}
	if !verbose {
		return
	}
	for _, detail := range report.Details {
		fmt.Printf("\n[ERROR] %s\n", detail.Name)
		printCheckDetail("Unhealthy pods", detail.UnhealthyPods)
		printCheckDetail("Workloads", detail.Workloads)
		printCheckDetail("Services", detail.Services)
		printCheckDetail("Recent events", detail.Events)
	}
}

func printCheckDetail(label string, entries []string) {
	if len(entries) == 0 {
		return
	}
	fmt.Printf("\n%s:\n", label)
	for _, entry := range entries {
		fmt.Printf("  %s\n", entry)
	}
}

func runPreflight(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Println("Usage: eva preflight gpu [--config FILE] [--release PATH]")
		fmt.Println("       Defaults to the current server. Only --config selects configured hosts; no extra confirmation.")
		fmt.Println("       Checks target GPUs and applies missing driver/MIG configuration; records an Operation.")
		fmt.Println("       eva preflight argocd --config FILE|--site ID|--workspace PATH [--release PATH] [--runtime-root PATH]")
		return nil
	}
	if args[0] == "gpu" {
		return runInstallMode(args[1:], true)
	}
	if args[0] == "argocd" {
		return runArgoCDPreflight(args[1:])
	}
	return fmt.Errorf("unknown preflight command %q", args[0])
}

func runArgoCDPreflight(args []string) error {
	flags := flag.NewFlagSet("preflight argocd", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	siteID := flags.String("site", "", "site identifier")
	workspaceRoot := flags.String("workspace", "", "workspace path")
	configFile := flags.String("config", "", "single installer YAML file (0600)")
	releaseInput := flags.String("release", "", "release directory or release.yaml path")
	installRoot := flags.String("install-root", release.DefaultInstallRoot, "prepared Release installation directory")
	runtimeRoot := flags.String("runtime-root", runtime.DefaultRoot, "managed runtime directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf(
			"unexpected preflight argocd arguments: %s",
			strings.Join(flags.Args(), " "),
		)
	}
	workspaceResolved, err := workspace.Resolve(workspace.Options{SiteID: *siteID, Workspace: *workspaceRoot, ConfigFile: *configFile, CacheRoot: userWorkspaceCacheRoot()})
	if err != nil {
		return err
	}
	preflight, err := newArgoCDPreflight()
	if err != nil {
		return err
	}
	defer preflight.Close()
	// Select the Release exactly like eva install: explicit, then the Current
	// Release, then the working directory. On a Remote Target the Current
	// Release is the published inbox Release, not the operator's directory.
	selected, err := selectRelease(*releaseInput)
	if err != nil {
		return err
	}
	releaseResolved := selected.Resolved
	printSelectedRelease(releaseResolved, selected.Source)
	// The precondition runs Ansible, so a first Remote Target needs the
	// published Runtime artifact installed first, from the original Release.
	if err := ensureInstallRuntimeForRepository(*runtimeRoot, releaseResolved, workspaceResolved.Config.Repository.Mode, workspaceResolved.Config.Repository.Registry, workspaceResolved.Config.Repository.Project); err != nil {
		return err
	}
	if !releaseResolved.Prepared {
		prepared, err := release.Prepare(
			releaseResolved,
			*installRoot,
		)
		if err != nil {
			return fmt.Errorf(
				"prepare Release for Argo CD preflight: %w",
				err,
			)
		}
		releaseResolved, err = release.Resolve(prepared.Root)
		if err != nil {
			return fmt.Errorf(
				"resolve prepared Release %s: %w",
				prepared.Root,
				err,
			)
		}
		fmt.Printf("release prepared: %s\n", prepared.Root)
	}
	document := plan.Build(
		workspaceResolved,
		releaseResolved,
		time.Now(),
	)
	releaseRoot, err := runArgoCDPrecondition(apply.Options{RuntimeRoot: *runtimeRoot, Stdout: os.Stdout, Stderr: os.Stderr}, document)
	if err != nil {
		return err
	}
	if err := preflight.Run(document, releaseRoot); err != nil {
		return err
	}
	printStatus(
		os.Stdout,
		"[OK] Argo CD handoff preflight passed.",
	)
	return nil
}

func runTroubleshoot(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		troubleshootUsage()
		return nil
	}
	if args[0] != "apt" {
		return fmt.Errorf("unknown troubleshoot command %q", args[0])
	}
	flags := flag.NewFlagSet("troubleshoot apt", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	fixKnown := flags.Bool("fix-known", false, "apply an explicitly supported APT remediation")
	yes := flags.Bool("yes", false, "confirm --fix-known without a prompt")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected troubleshoot apt arguments: %s", strings.Join(flags.Args(), " "))
	}
	if *yes && !*fixKnown {
		return errors.New("--yes requires --fix-known for troubleshoot apt")
	}

	service := newAPTService()
	diagnosis, err := service.Check()
	if err != nil {
		return err
	}
	if diagnosis.Healthy {
		fmt.Println("APT repository validation passed.")
		return nil
	}
	fmt.Fprint(os.Stderr, diagnosis.KnownProblemReport())
	if !*fixKnown {
		return remediationCommandError()
	}
	if !*yes {
		if err := confirmAPTRemediation(); err != nil {
			return err
		}
	}
	if err := service.RemediateKnownJenkins(); err != nil {
		return err
	}
	fmt.Println("Jenkins APT repository remediation succeeded.")
	return nil
}

func troubleshootUsage() {
	fmt.Println("Usage: eva troubleshoot apt [--fix-known --yes]")
	fmt.Println("")
	fmt.Println("Diagnoses local APT repository validation without changing configuration.")
	fmt.Println("--fix-known repairs an explicitly supported issue only after dedicated approval.")
}

func confirmAPTRemediation() error {
	info, err := stdinStat()
	if err != nil {
		return fmt.Errorf("inspect terminal for APT remediation approval: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return remediationApprovalError()
	}
	fmt.Fprint(os.Stderr, "Apply this remediation? [y/N]: ")
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(answer) == 0 {
		return fmt.Errorf("read APT remediation approval: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(answer), "y") || strings.EqualFold(strings.TrimSpace(answer), "yes") {
		return nil
	}
	return errors.New("APT remediation cancelled")
}

func remediationApprovalError() error {
	return &displayedError{message: `[ERROR] Interactive approval is required for external APT remediation.

Run one of:

  eva troubleshoot apt

  eva troubleshoot apt --fix-known --yes`}
}

func remediationCommandError() error {
	return &displayedError{message: `Known APT remediation was not applied.

Run one of:

  eva troubleshoot apt --fix-known --yes`}
}

func runVerify(args []string) error {
	flags := flag.NewFlagSet("verify", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	input := flags.String("release", "", "release directory, release.yaml path, or Airgap Bundle path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected verify arguments: %s", strings.Join(flags.Args(), " "))
	}
	if flags.NArg() == 1 {
		if *input != "" {
			return errors.New("use either --release or one release path argument, not both")
		}
		*input = flags.Arg(0)
	}

	if release.IsArchiveInput(*input) {
		metadata, err := release.VerifyAirgapBundle(*input)
		if err != nil {
			return err
		}
		fmt.Printf("Airgap Bundle is valid: %s (version=%s, platform=%s/%s)\n", *input, metadata.Version, metadata.Platform.OS, metadata.Platform.Arch)
		return nil
	}
	selected, err := selectRelease(*input)
	if err != nil {
		return err
	}
	resolved := selected.Resolved
	printSelectedRelease(resolved, selected.Source)
	fmt.Printf("release is valid: %s (version=%s, platform=%s/%s)\n", resolved.Root, resolved.Metadata.Version, resolved.Metadata.Platform.OS, resolved.Metadata.Platform.Arch)
	return nil
}

func selectRelease(input string) (release.Selected, error) {
	return release.Select(release.SelectionOptions{
		Explicit: input, ReceiptPath: defaultCurrentReleaseReceiptPath, InboxRoot: defaultRemoteInboxRoot,
	})
}

func printSelectedRelease(resolved release.Resolved, source release.SelectionSource) {
	fmt.Printf("[INFO] release=%s\n", resolved.Metadata.Version)
	fmt.Printf("[INFO] release_root=%s\n", resolved.Root)
	fmt.Printf("[INFO] release_source=%s\n", source)
}

func runApply(args []string) error {
	flags := flag.NewFlagSet("apply", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	yes := flags.Bool("yes", false, "confirm target changes without a prompt")
	stateRoot := flags.String("state-root", userStateRoot(), "operation state directory")
	logRoot := flags.String("log-root", userLogRoot(), "operation log directory")
	runtimeRoot := flags.String("runtime-root", runtime.DefaultRoot, "managed runtime directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected apply arguments: %s", strings.Join(flags.Args(), " "))
	}

	var (
		record operation.Record
		err    error
	)
	if flags.NArg() == 0 {
		record, err = operation.Latest(*stateRoot)
	} else {
		record, err = operation.Load(*stateRoot, flags.Arg(0))
	}
	if err != nil {
		return err
	}
	if !*yes {
		if err := confirmApply(record); err != nil {
			return err
		}
	}
	document, err := operation.LoadPlan(*stateRoot, record)
	if err != nil {
		return err
	}
	if document.ExecutionMode == remote.InstallerExecutionMode {
		completed, err := executeRemoteOperation(record, document, *stateRoot, *logRoot)
		printOperation(completed)
		return err
	}
	completed, err := apply.Execute(apply.Options{
		StateRoot: *stateRoot, LogRoot: *logRoot, RuntimeRoot: *runtimeRoot,
		ArgoCDReceiptRoot: argoCDReceiptRoot(document),
		BeforeStep:        requireLocalHarborForStep,
		AfterPrecondition: requireNoArgoCDTracking, Stdout: os.Stdout, Stderr: os.Stderr,
	}, record)
	printOperation(completed)
	printCompletedAccess(completed, *stateRoot, *runtimeRoot)
	return err
}

func runRetry(args []string) error {
	flags := flag.NewFlagSet("retry", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	yes := flags.Bool("yes", false, "confirm retry without a prompt")
	stateRoot := flags.String("state-root", userStateRoot(), "operation state directory")
	logRoot := flags.String("log-root", userLogRoot(), "operation log directory")
	runtimeRoot := flags.String("runtime-root", runtime.DefaultRoot, "managed runtime directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("unexpected retry arguments: %s", strings.Join(flags.Args(), " "))
	}

	var (
		source operation.Record
		err    error
	)
	if flags.NArg() == 0 {
		source, err = operation.Latest(*stateRoot)
	} else {
		source, err = operation.Load(*stateRoot, flags.Arg(0))
	}
	if err != nil {
		return err
	}
	if source.Status != operation.Failed {
		return fmt.Errorf("operation %s has status %q; only failed operations can be retried", source.ID, source.Status)
	}
	if !*yes {
		if err := confirmRetry(source); err != nil {
			return err
		}
	}
	retry, err := operation.Retry(*stateRoot, source, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("retry source: %s\n", source.ID)
	document, err := operation.LoadPlan(*stateRoot, retry)
	if err != nil {
		return err
	}
	if document.ExecutionMode == remote.InstallerExecutionMode {
		completed, err := executeRemoteOperation(retry, document, *stateRoot, *logRoot)
		printOperation(completed)
		return err
	}
	completed, err := apply.Execute(apply.Options{
		StateRoot: *stateRoot, LogRoot: *logRoot, RuntimeRoot: *runtimeRoot,
		ArgoCDReceiptRoot: argoCDReceiptRoot(document),
		BeforeStep:        requireLocalHarborForStep,
		AfterPrecondition: requireNoArgoCDTracking, Stdout: os.Stdout, Stderr: os.Stderr,
	}, retry)
	printOperation(completed)
	printCompletedAccess(completed, *stateRoot, *runtimeRoot)
	return err
}

func printCompletedAccess(record operation.Record, stateRoot, runtimeRoot string) {
	if record.Status != operation.Succeeded {
		return
	}
	document, err := operation.LoadPlan(stateRoot, record)
	if err != nil {
		return
	}
	resolvedRuntime, runtimeErr := runtime.Resolve(runtimeRoot)
	access.Print(os.Stdout, access.Discover(document, access.Options{
		Run:               checkPlanRunner(resolvedRuntime, runtimeErr == nil, document),
		HarborReceiptPath: defaultRemoteBootstrapReceiptPath,
	}))
}

func confirmApply(record operation.Record) error {
	info, err := stdinStat()
	if err != nil {
		return fmt.Errorf("inspect terminal for apply confirmation: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("eva apply requires --yes when standard input is not a terminal")
	}
	fmt.Fprintf(os.Stderr, "Apply operation %s for site %s? [y/N]: ", record.ID, record.SiteID)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(answer) == 0 {
		return fmt.Errorf("read apply confirmation: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(answer), "y") || strings.EqualFold(strings.TrimSpace(answer), "yes") {
		return nil
	}
	return errors.New("apply cancelled")
}

func confirmRetry(record operation.Record) error {
	info, err := stdinStat()
	if err != nil {
		return fmt.Errorf("inspect terminal for retry confirmation: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return errors.New("eva retry requires --yes when standard input is not a terminal")
	}
	fmt.Fprintf(os.Stderr, "Retry failed operation %s for site %s? [y/N]: ", record.ID, record.SiteID)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(answer) == 0 {
		return fmt.Errorf("read retry confirmation: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(answer), "y") || strings.EqualFold(strings.TrimSpace(answer), "yes") {
		return nil
	}
	return errors.New("retry cancelled")
}

func runRuntime(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		runtimeUsage()
		return nil
	}

	command := args[0]
	flags := flag.NewFlagSet("runtime "+command, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	root := flags.String("runtime-root", runtime.DefaultRoot, "managed runtime directory")
	source := flags.String("source", "", "extracted runtime payload directory")
	offline := flags.String("offline", "", "eva-offline archive path")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected runtime arguments: %s", strings.Join(flags.Args(), " "))
	}

	switch command {
	case "install":
		if *source == "" || *offline != "" {
			return errors.New("runtime install requires --source PATH")
		}
		resolved, err := runtime.Install(*source, *root)
		if err != nil {
			return err
		}
		fmt.Printf("runtime installed: %s (version=%s)\n", resolved.Root, resolved.Descriptor.Version)
	case "bootstrap":
		if *source != "" {
			return errors.New("runtime bootstrap does not support --source; use runtime install --source PATH")
		}
		var resolved runtime.Resolved
		var err error
		if *offline != "" {
			resolved, err = runtime.BootstrapOffline(*offline, *root)
		} else {
			resolved, err = runtime.BootstrapOnline(*root)
		}
		if err != nil {
			return err
		}
		fmt.Printf("runtime bootstrapped: %s (version=%s)\n", resolved.Root, resolved.Descriptor.Version)
	case "validate":
		if *source != "" || *offline != "" {
			return errors.New("--source and --offline are only supported by runtime install or bootstrap")
		}
		resolved, err := runtime.Resolve(*root)
		if err != nil {
			return err
		}
		fmt.Printf("runtime is valid: %s (version=%s)\n", resolved.Root, resolved.Descriptor.Version)
	case "show":
		if *source != "" || *offline != "" {
			return errors.New("--source and --offline are only supported by runtime install or bootstrap")
		}
		resolved, err := runtime.Resolve(*root)
		if err != nil {
			return err
		}
		fmt.Printf("runtime: %s\n", resolved.Root)
		fmt.Printf("descriptor: %s\n", resolved.DescriptorPath)
		fmt.Printf("version: %s\n", resolved.Descriptor.Version)
		for _, name := range resolved.ToolNames() {
			path, err := resolved.ToolPath(name)
			if err != nil {
				return err
			}
			fmt.Printf("tool: %s (%s)\n", name, path)
		}
	default:
		return fmt.Errorf("unknown runtime command %q", command)
	}
	return nil
}

func runtimeUsage() {
	fmt.Println("Usage: eva runtime install --source PATH [--runtime-root PATH]")
	fmt.Println("       eva runtime bootstrap [--offline PATH] [--runtime-root PATH]")
	fmt.Println("       eva runtime <validate|show> [--runtime-root PATH]")
	fmt.Println("")
	fmt.Printf("The managed Runtime defaults to %s. Without --offline, bootstrap downloads the pinned Online Runtime.\n", runtime.DefaultRoot)
}

func runShell(args []string) error {
	flags := flag.NewFlagSet("shell", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	runtimeRoot := flags.String("runtime-root", runtime.DefaultRoot, "managed runtime directory")
	siteID := flags.String("site", "", "site identifier")
	workspaceRoot := flags.String("workspace", "", "workspace path")
	releasePath := flags.String("release", "", "prepared Release directory or release.yaml path")
	shellPath := flags.String("shell", "", "shell executable path")
	commandText := flags.String("command", "", "run a shell command instead of starting an interactive shell")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected shell arguments: %s", strings.Join(flags.Args(), " "))
	}

	resolvedRuntime, err := runtime.Resolve(*runtimeRoot)
	if err != nil {
		return err
	}
	environment, err := shellEnvironment(os.Environ(), resolvedRuntime, *siteID, *workspaceRoot, *releasePath)
	if err != nil {
		return err
	}
	executable, err := resolveShellExecutable(*shellPath)
	if err != nil {
		return err
	}

	fmt.Fprintln(os.Stderr, "[WARN] eva shell commands are not recorded in operation state and can diverge from CLI-managed state")
	command := exec.Command(executable)
	if *commandText != "" {
		command = exec.Command(executable, "-lc", *commandText)
	}
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	command.Env = environment
	if err := command.Run(); err != nil {
		return fmt.Errorf("run EVA shell: %w", err)
	}
	return nil
}

func shellEnvironment(base []string, resolvedRuntime runtime.Resolved, siteID, workspaceRoot, releasePath string) ([]string, error) {
	values := make(map[string]string, len(base)+6)
	for _, entry := range base {
		name, value, found := strings.Cut(entry, "=")
		if found {
			values[name] = value
		}
	}
	values["EVA_RUNTIME_ROOT"] = resolvedRuntime.Root
	values["EVA_TOOL_EXECUTABLE"] = ""
	if executable, err := os.Executable(); err == nil {
		if canonical, err := filepath.EvalSymlinks(executable); err == nil {
			values["EVA_TOOL_EXECUTABLE"] = canonical
		}
	}
	values["ANSIBLE_COLLECTIONS_PATH"] = prependEnvironmentPath(resolvedRuntime.CollectionPath(), values["ANSIBLE_COLLECTIONS_PATH"])
	pathEntries := resolvedRuntime.ToolDirectories()
	if values["PATH"] != "" {
		pathEntries = append(pathEntries, values["PATH"])
	}
	values["PATH"] = strings.Join(pathEntries, string(os.PathListSeparator))

	if siteID != "" || workspaceRoot != "" {
		resolvedWorkspace, err := workspace.Resolve(workspace.Options{SiteID: siteID, Workspace: workspaceRoot})
		if err != nil {
			return nil, err
		}
		for name, value := range resolvedWorkspace.Environment() {
			values[name] = value
		}
	}
	if releasePath != "" {
		resolvedRelease, err := release.Resolve(releasePath)
		if err != nil {
			return nil, err
		}
		values["EVA_RELEASE_ROOT"] = resolvedRelease.Root
		values["EVA_RELEASE_VERSION"] = resolvedRelease.Metadata.Version
		values["EVA_REPO_ROOT"] = resolvedRelease.Root
	}

	environment := make([]string, 0, len(values))
	for name, value := range values {
		environment = append(environment, name+"="+value)
	}
	sort.Strings(environment)
	return environment, nil
}

func resolveShellExecutable(requested string) (string, error) {
	if requested == "" {
		requested = os.Getenv("SHELL")
	}
	if requested == "" {
		requested = "/bin/bash"
	}
	if !filepath.IsAbs(requested) {
		return "", errors.New("--shell must be an absolute executable path")
	}
	path, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return "", fmt.Errorf("resolve shell executable: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read shell executable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("shell executable is not executable: %s", path)
	}
	return path, nil
}

func runExec(args []string) error {
	flags := flag.NewFlagSet("exec", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	root := flags.String("runtime-root", runtime.DefaultRoot, "managed runtime directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return errors.New("an EVA managed runtime command is required")
	}

	resolved, err := runtime.Resolve(*root)
	if err != nil {
		return err
	}
	path, err := resolved.ToolPath(flags.Arg(0))
	if err != nil {
		return err
	}
	command := exec.Command(path, flags.Args()[1:]...)
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	command.Env = runtimeEnvironment(os.Environ(), resolved)
	if err := command.Run(); err != nil {
		return fmt.Errorf("run EVA managed runtime command %q: %w", flags.Arg(0), err)
	}
	return nil
}

func runtimeEnvironment(base []string, resolved runtime.Resolved) []string {
	values := make(map[string]string, len(base)+2)
	for _, entry := range base {
		name, value, found := strings.Cut(entry, "=")
		if found {
			values[name] = value
		}
	}
	values["EVA_RUNTIME_ROOT"] = resolved.Root
	values["EVA_TOOL_EXECUTABLE"] = ""
	if executable, err := os.Executable(); err == nil {
		if canonical, err := filepath.EvalSymlinks(executable); err == nil {
			values["EVA_TOOL_EXECUTABLE"] = canonical
		}
	}
	values["ANSIBLE_COLLECTIONS_PATH"] = prependEnvironmentPath(resolved.CollectionPath(), values["ANSIBLE_COLLECTIONS_PATH"])
	environment := make([]string, 0, len(values))
	for name, value := range values {
		environment = append(environment, name+"="+value)
	}
	sort.Strings(environment)
	return environment
}

func prependEnvironmentPath(path, existing string) string {
	if existing == "" {
		return path
	}
	return path + string(os.PathListSeparator) + existing
}

func printOperation(record operation.Record) {
	fmt.Printf("operation: %s\n", record.ID)
	fmt.Printf("status: %s\n", record.Status)
	fmt.Printf("site: %s\n", record.SiteID)
	fmt.Printf("release: %s\n", record.ReleaseVersion)
	if record.HasOverrides {
		fmt.Println("field overrides: true")
	}
	if record.SourceOperationID != "" {
		fmt.Printf("retry source: %s\n", record.SourceOperationID)
	}
	if record.RetryOperationID != "" {
		fmt.Printf("retry operation: %s\n", record.RetryOperationID)
	}
	fmt.Printf("created: %s\n", record.CreatedAt.UTC().Format(time.RFC3339))
	fmt.Printf("updated: %s\n", record.UpdatedAt.UTC().Format(time.RFC3339))
	if !record.StartedAt.IsZero() {
		fmt.Printf("started: %s\n", record.StartedAt.UTC().Format(time.RFC3339))
	}
	if !record.CompletedAt.IsZero() {
		fmt.Printf("completed: %s\n", record.CompletedAt.UTC().Format(time.RFC3339))
	}
	fmt.Printf("plan: %s\n", record.PlanPath)
	if record.ResultPath != "" {
		fmt.Printf("result: %s\n", record.ResultPath)
	}
	if record.LogDirectory != "" {
		fmt.Printf("logs: %s\n", record.LogDirectory)
	}
}

func overrideComponents(document plan.Document) string {
	components := make([]string, 0, len(document.Overrides))
	for component := range document.Overrides {
		components = append(components, component)
	}
	sort.Strings(components)
	return strings.Join(components, ",")
}

func overrideMessages(document plan.Document) []string {
	if len(document.Overrides) == 0 {
		return nil
	}
	messages := []string{"[WARN] field override detected: components=" + overrideComponents(document)}
	components := make([]string, 0, len(document.Overrides))
	for component := range document.Overrides {
		components = append(components, component)
	}
	sort.Strings(components)
	for _, component := range components {
		override := document.Overrides[component]
		messages = append(messages, "[INFO] component="+component)
		if override.Chart == nil || override.Chart.ChartMetadata == nil {
			continue
		}
		metadata := override.Chart.ChartMetadata
		messages = append(messages, "[INFO] chart_source=local_override chart="+metadata.Name+" version="+metadata.Version)
		if !metadata.NameMatches {
			messages = append(messages, "[WARN] chart name differs: component="+component+" expected="+metadata.ExpectedName+" actual="+metadata.Name)
		}
	}
	return messages
}

func printWorkspace(resolved workspace.Resolved) {
	components := make([]string, 0, len(resolved.Config.Components))
	for component, selected := range resolved.Config.Components {
		if selected {
			components = append(components, component)
		}
	}
	sort.Strings(components)

	fmt.Printf("site: %s\n", resolved.SiteID)
	fmt.Printf("workspace: %s\n", resolved.Root)
	fmt.Printf("site input: %s\n", resolved.ConfigPath)
	fmt.Printf("repository mode: %s (%s)\n", resolved.Config.Repository.Mode, resolved.AnsibleMode)
	if registry := resolved.Config.Repository.Registry; registry != "" {
		fmt.Printf("registry: %s\n", registry)
	}
	fmt.Printf("project: %s\n", resolved.Config.Repository.Project)
	fmt.Printf("components: %s\n", strings.Join(components, ", "))
}

type stringList []string

func (values *stringList) String() string {
	return strings.Join(*values, ",")
}

func (values *stringList) Set(value string) error {
	if value == "" {
		return errors.New("option requires a non-empty value")
	}
	*values = append(*values, value)
	return nil
}

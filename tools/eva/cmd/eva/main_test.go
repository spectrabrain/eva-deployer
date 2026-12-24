package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	gort "runtime"
	"strings"
	"testing"
	"time"

	"eva-deployer/tools/eva/internal/airgap"
	"eva-deployer/tools/eva/internal/apply"
	"eva-deployer/tools/eva/internal/apt"
	"eva-deployer/tools/eva/internal/health"
	"eva-deployer/tools/eva/internal/operation"
	"eva-deployer/tools/eva/internal/plan"
	"eva-deployer/tools/eva/internal/release"
	remotecommand "eva-deployer/tools/eva/internal/remote"
	"eva-deployer/tools/eva/internal/runtime"
	"eva-deployer/tools/eva/internal/workspace"
)

func TestRunAirgapHelpAndValidation(t *testing.T) {
	for _, args := range [][]string{{"airgap"}, {"airgap", "help"}, {"airgap", "prepare", "--help"}} {
		if err := run(args); err != nil {
			t.Fatalf("help %q: %v", args, err)
		}
	}
	for _, args := range [][]string{
		{"airgap", "unknown"},
		{"airgap", "prepare"},
		{"airgap", "prepare", "--yes"},
		{"airgap", "prepare", "--yes", "--output", "out.tar.gz", "--vllm-profile", "unsupported"},
		{"airgap", "prepare", "--yes", "--output", "out.tar.gz", "--vllm-profile", "L40sx1", "--release", "input.tar.gz"},
		{"airgap", "prepare", "--yes", "--output", "out.tar.gz", "--vllm-profile", "L40sx1", "extra"},
	} {
		if err := run(args); err == nil {
			t.Fatalf("accepted invalid args %q", args)
		}
	}
}

func TestRunAirgapPrepareDoesNotRequireHarbor(t *testing.T) {
	root := writeRemotePublishRelease(t)
	previousPrepare, previousValidate := prepareAirgapBundle, validateRemoteAWSCredential
	previousCredential, previousHarbor := defaultRemoteAWSCredentialPath, defaultRemoteBootstrapReceiptPath
	defer func() {
		prepareAirgapBundle, validateRemoteAWSCredential = previousPrepare, previousValidate
		defaultRemoteAWSCredentialPath, defaultRemoteBootstrapReceiptPath = previousCredential, previousHarbor
	}()
	defaultRemoteAWSCredentialPath = filepath.Join(t.TempDir(), "credential", "aws_key.ini")
	defaultRemoteBootstrapReceiptPath = filepath.Join(t.TempDir(), "no-harbor-receipt.yaml")
	credential := remotecommand.AWSCredential{AccessKeyID: "fixture-access", SecretAccessKey: "fixture-private", Region: "ap-northeast-2"}
	if err := remotecommand.WriteAWSCredential(defaultRemoteAWSCredentialPath, credential); err != nil {
		t.Fatal(err)
	}
	validateRemoteAWSCredential = func(context.Context, remotecommand.AWSCredential) error { return nil }
	var received airgap.Options
	prepareAirgapBundle = func(_ context.Context, options airgap.Options) (string, error) {
		received = options
		return options.Output, nil
	}
	output := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := run([]string{"airgap", "prepare", "--release", root, "--output", output, "--vllm-profile", "L40sx1", "--target-kernel", "6.17.0-1025-oem", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if received.Release.Root != root || received.Output != output || received.VLLMProfile != "L40sx1" || received.DriverPackage != "nvidia-driver-580" || received.AWSCredential != credential {
		t.Fatalf("incorrect preparation inputs: release=%s output=%s profile=%s driver=%s", received.Release.Root, received.Output, received.VLLMProfile, received.DriverPackage)
	}
}

func TestRunAirgapMissingCredentialDoesNotStartPreparation(t *testing.T) {
	root := writeRemotePublishRelease(t)
	previousPrepare, previousCredential, previousStat := prepareAirgapBundle, defaultRemoteAWSCredentialPath, stdinStat
	defer func() {
		prepareAirgapBundle, defaultRemoteAWSCredentialPath, stdinStat = previousPrepare, previousCredential, previousStat
	}()
	defaultRemoteAWSCredentialPath = filepath.Join(t.TempDir(), "missing-aws.ini")
	stdinStat = func() (os.FileInfo, error) { return os.Stat(filepath.Join(root, "release.yaml")) }
	called := false
	prepareAirgapBundle = func(context.Context, airgap.Options) (string, error) { called = true; return "", nil }
	err := run([]string{"airgap", "prepare", "--release", root, "--output", filepath.Join(t.TempDir(), "bundle.tar.gz"), "--vllm-profile", "L40sx1", "--target-kernel", "6.17.0-1025-oem", "--yes"})
	if err == nil || !strings.Contains(err.Error(), "Airgap preparation") || called {
		t.Fatalf("missing credential: error=%v called=%v", err, called)
	}
}

func TestRunRemoteHelpAndUnknownCommand(t *testing.T) {
	for _, arguments := range [][]string{{"remote"}, {"remote", "help"}, {"remote", "--help"}, {"remote", "bootstrap", "--help"}, {"remote", "publish", "--help"}, {"remote", "prepare", "--help"}, {"remote", "verify", "--help"}} {
		if err := run(arguments); err != nil {
			t.Fatalf("run(%q) error = %v", arguments, err)
		}
	}
	if err := run([]string{"remote", "unknown"}); err == nil || !strings.Contains(err.Error(), "unknown remote command") {
		t.Fatalf("run(remote unknown) error = %v", err)
	}
}

func TestRunRemoteBootstrapRequiresRegistryAndConfirmation(t *testing.T) {
	previous := newRemoteBootstrapService
	previousReceiptPath := defaultRemoteBootstrapReceiptPath
	defer func() { newRemoteBootstrapService = previous; defaultRemoteBootstrapReceiptPath = previousReceiptPath }()
	defaultRemoteBootstrapReceiptPath = filepath.Join(t.TempDir(), "harbor.yaml")
	called := false
	newRemoteBootstrapService = func() remotecommand.BootstrapService {
		return remotecommand.BootstrapService{EnsureRuntime: func(context.Context) error { return nil }, EnsureDocker: func(context.Context) error { return nil }, EnsureHarbor: func(context.Context, string, string, bool) (remotecommand.HarborReceipt, error) {
			called = true
			return remotecommand.HarborReceipt{SchemaVersion: "v1", ManagedBy: "eva", Registry: "harbor.example.internal:32080", Project: "eva", HarborVersion: "2.15.2", InstallRoot: "/opt/eva/harbor", DataRoot: "/var/lib/eva/harbor", Protocol: "http"}, nil
		}, CheckHarbor: func(context.Context, remotecommand.HarborReceipt) error { return nil }, Login: func(context.Context, string, string, string) error { return nil }, Credential: func(string) bool { return true }, Password: func(remotecommand.HarborReceipt) (string, error) { return "test-password", nil }}
	}
	if err := run([]string{"remote", "bootstrap", "--registry", "harbor.example.internal:32080", "--yes"}); err != nil {
		t.Fatalf("bootstrap error = %v", err)
	}
	if !called {
		t.Fatal("bootstrap Harbor service was not called")
	}
	if err := run([]string{"remote", "bootstrap", "--yes"}); err != nil {
		t.Fatalf("bootstrap did not revalidate configured receipt: %v", err)
	}
	if err := run([]string{"remote", "bootstrap", "--registry", "harbor.example.internal:32080"}); err == nil {
		t.Fatal("bootstrap accepted missing confirmation")
	}
}

func TestRunRemotePublishForwardsPositionalReleasePath(t *testing.T) {
	releaseRoot := writeRemotePublishRelease(t)
	var gotArguments []string
	restore := replaceRemoteService(t, func() remotecommand.Service {
		return remotecommand.Service{
			ResolveBackend: func() (string, error) { return "/fixture/publish", nil },
			ResolvePayload: func(release.Resolved, string, string) (remotecommand.PayloadSource, error) {
				return remotecommand.PayloadSource{Directory: "/fixture/payload"}, nil
			},
			ResolveRuntime: func(release.Resolved, string, string) (remotecommand.RuntimeArtifactSource, error) {
				return remotecommand.RuntimeArtifactSource{Directory: "/fixture/runtime"}, nil
			},
			Run: func(_ string, arguments []string, _ remotecommand.Streams) error {
				gotArguments = append([]string(nil), arguments...)
				return nil
			},
		}
	})
	defer restore()

	if err := run([]string{"remote", "publish", releaseRoot, "--registry", "harbor.example.internal:32080", "--target", "eva@target.example.internal"}); err != nil {
		t.Fatalf("run(remote publish) error = %v", err)
	}
	want := []string{"--release-dir", releaseRoot, "--runtime-dir", "/fixture/runtime", "--payload-dir", "/fixture/payload", "--target", "eva@target.example.internal"}
	if !reflect.DeepEqual(gotArguments, want) {
		t.Fatalf("forwarded arguments = %#v, want %#v", gotArguments, want)
	}
}

func TestRunRemotePublishAcceptsPathAfterTargetAndDefaultsToCurrentDirectory(t *testing.T) {
	releaseRoot := writeRemotePublishRelease(t)
	restore := replaceRemoteService(t, func() remotecommand.Service {
		return remotecommand.Service{
			ResolveBackend: func() (string, error) { return "/fixture/publish", nil },
			ResolvePayload: func(release.Resolved, string, string) (remotecommand.PayloadSource, error) {
				return remotecommand.PayloadSource{Directory: "/fixture/payload"}, nil
			},
			ResolveRuntime: func(release.Resolved, string, string) (remotecommand.RuntimeArtifactSource, error) {
				return remotecommand.RuntimeArtifactSource{Directory: "/fixture/runtime"}, nil
			},
			Run: func(string, []string, remotecommand.Streams) error { return nil },
		}
	})
	defer restore()

	if err := run([]string{"remote", "publish", "--registry", "harbor.example.internal:32080", "--target", "eva@10.159.56.196", releaseRoot}); err != nil {
		t.Fatalf("run(remote publish path after target) error = %v", err)
	}
	previousDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(releaseRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previousDirectory) })
	if err := run([]string{"remote", "publish", "--registry", "harbor.example.internal:32080", "--target", "eva@target.example.internal"}); err != nil {
		t.Fatalf("run(remote publish default path) error = %v", err)
	}
}

func TestRunRemotePublishAcceptsRepeatedTargets(t *testing.T) {
	releaseRoot := writeRemotePublishRelease(t)
	var targets []string
	restore := replaceRemoteService(t, func() remotecommand.Service {
		return remotecommand.Service{
			ResolveBackend: func() (string, error) { return "/fixture/publish", nil },
			ResolvePayload: func(release.Resolved, string, string) (remotecommand.PayloadSource, error) {
				return remotecommand.PayloadSource{Directory: "/fixture/payload"}, nil
			},
			ResolveRuntime: func(release.Resolved, string, string) (remotecommand.RuntimeArtifactSource, error) {
				return remotecommand.RuntimeArtifactSource{Directory: "/fixture/runtime"}, nil
			},
			Run: func(_ string, arguments []string, _ remotecommand.Streams) error {
				targets = append(targets, arguments[len(arguments)-1])
				return nil
			},
		}
	})
	defer restore()
	if err := run([]string{"remote", "publish", releaseRoot, "--registry", "harbor.example.internal:32080", "--target", "eva@first.example.internal", "--target", "eva@second.example.internal"}); err != nil {
		t.Fatalf("run(remote publish repeated targets) error = %v", err)
	}
	if got, want := strings.Join(targets, ","), "eva@first.example.internal,eva@second.example.internal"; got != want {
		t.Fatalf("targets=%s, want %s", got, want)
	}
}

func TestRunRemotePublishRejectsInvalidArguments(t *testing.T) {
	for _, arguments := range [][]string{
		{"remote", "publish"},
		{"remote", "publish", "--target"},
		{"remote", "publish", "--unknown", "value"},
		{"remote", "publish", "one", "two", "--target", "target"},
	} {
		if err := run(arguments); err == nil {
			t.Fatalf("run(%q) succeeded", arguments)
		}
	}
}

func TestNormalizeRemotePrepareArgsAcceptsBothPositionalPlacements(t *testing.T) {
	for _, input := range [][]string{
		{"/release", "--registry", "harbor.example.internal:32080"},
		{"--registry", "harbor.example.internal:32080", "/release"},
	} {
		got, err := normalizeRemotePrepareArgs(input)
		if err != nil {
			t.Fatalf("normalizeRemotePrepareArgs(%q) error = %v", input, err)
		}
		want := []string{"--registry", "harbor.example.internal:32080", "/release"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("normalizeRemotePrepareArgs(%q) = %q, want %q", input, got, want)
		}
	}
	for _, input := range [][]string{{"--registry"}, {"--unknown", "x"}, {"one", "two", "--registry", "registry"}} {
		if _, err := normalizeRemotePrepareArgs(input); err == nil {
			t.Fatalf("normalizeRemotePrepareArgs(%q) succeeded", input)
		}
	}
}

func TestNormalizeRemoteVerifyArgsMatchesPrepareContract(t *testing.T) {
	for _, input := range [][]string{{"/release", "--registry", "harbor.example.internal:32080"}, {"--registry", "harbor.example.internal:32080", "/release"}} {
		prepare, prepareErr := normalizeRemotePrepareArgs(input)
		verify, verifyErr := normalizeRemoteRepositoryArgs(input, "verify")
		if prepareErr != nil || verifyErr != nil || !reflect.DeepEqual(prepare, verify) {
			t.Fatalf("normalization mismatch for %q: prepare=%q/%v verify=%q/%v", input, prepare, prepareErr, verify, verifyErr)
		}
	}
	for _, input := range [][]string{{"--registry"}, {"--unknown", "x"}, {"one", "two", "--registry", "registry"}} {
		if _, err := normalizeRemoteRepositoryArgs(input, "verify"); err == nil {
			t.Fatalf("verify normalization accepted %q", input)
		}
	}
}

func TestRunRemoteVerifyForwardsResolvedReleaseWithoutBackend(t *testing.T) {
	isolateRemoteHarborReceipt(t)
	releaseRoot := writeRemotePublishRelease(t)
	previous := newRemoteVerifyService
	defer func() { newRemoteVerifyService = previous }()
	var received remotecommand.VerifyOptions
	newRemoteVerifyService = func() remotecommand.VerifyService {
		return remotecommand.VerifyService{VerifyFunc: func(options remotecommand.VerifyOptions) (remotecommand.VerifyResult, error) {
			received = options
			return remotecommand.VerifyResult{ReleaseVersion: options.Release.Metadata.Version, Registry: options.Registry, Project: "eva", ManifestPath: "/fixture/manifest.yaml"}, nil
		}}
	}
	if err := run([]string{"remote", "verify", "--registry", "harbor.example.internal:32080", releaseRoot}); err != nil {
		t.Fatalf("run(remote verify) error = %v", err)
	}
	if received.Release.Root != releaseRoot || received.Registry != "harbor.example.internal:32080" {
		t.Fatalf("verify options = %#v", received)
	}
}

func TestRunRemoteVerifyUsesCurrentReleaseWithoutPath(t *testing.T) {
	releaseRoot := writeRemotePublishRelease(t)
	directory := t.TempDir()
	previousBootstrapReceipt, previousCurrentReceipt := defaultRemoteBootstrapReceiptPath, defaultCurrentReleaseReceiptPath
	previousVerify := newRemoteVerifyService
	defer func() {
		defaultRemoteBootstrapReceiptPath, defaultCurrentReleaseReceiptPath = previousBootstrapReceipt, previousCurrentReceipt
		newRemoteVerifyService = previousVerify
	}()
	defaultRemoteBootstrapReceiptPath = filepath.Join(directory, "harbor.yaml")
	defaultCurrentReleaseReceiptPath = filepath.Join(directory, "releases", "current.yaml")
	if err := remotecommand.WriteHarborReceipt(defaultRemoteBootstrapReceiptPath, remotecommand.HarborReceipt{SchemaVersion: "v1", ManagedBy: "eva", Registry: "harbor.example.internal:32080", Project: "eva", HarborVersion: "2.15.2", InstallRoot: "/opt/eva/harbor", DataRoot: "/var/lib/eva/harbor", Protocol: "http"}); err != nil {
		t.Fatal(err)
	}
	resolved, err := release.Resolve(releaseRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := release.WriteCurrentReceipt(defaultCurrentReleaseReceiptPath, resolved, "eva-tool-installer", time.Now()); err != nil {
		t.Fatal(err)
	}
	var received remotecommand.VerifyOptions
	newRemoteVerifyService = func() remotecommand.VerifyService {
		return remotecommand.VerifyService{VerifyFunc: func(options remotecommand.VerifyOptions) (remotecommand.VerifyResult, error) {
			received = options
			return remotecommand.VerifyResult{ReleaseVersion: options.Release.Metadata.Version, Registry: options.Registry, Project: options.Project, ManifestPath: "/fixture/manifest.yaml"}, nil
		}}
	}
	if err := run([]string{"remote", "verify"}); err != nil {
		t.Fatalf("remote verify with Current Release: %v", err)
	}
	if received.Release.Root != releaseRoot {
		t.Fatalf("remote verify resolved %q, want Current Release %q", received.Release.Root, releaseRoot)
	}
}

func TestRunVerifyUsesCurrentReleaseReceiptAndExplicitOverride(t *testing.T) {
	currentRoot := writeRemotePublishRelease(t)
	overrideRoot := writeRemotePublishRelease(t)
	previousReceiptPath := defaultCurrentReleaseReceiptPath
	defer func() { defaultCurrentReleaseReceiptPath = previousReceiptPath }()
	defaultCurrentReleaseReceiptPath = filepath.Join(t.TempDir(), "releases", "current.yaml")
	current, err := release.Resolve(currentRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := release.WriteCurrentReceipt(defaultCurrentReleaseReceiptPath, current, "eva-tool-installer", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify"}); err != nil {
		t.Fatalf("verify with Current Release: %v", err)
	}
	if err := run([]string{"verify", "--release", overrideRoot}); err != nil {
		t.Fatalf("verify with explicit Release: %v", err)
	}
	receipt, err := release.LoadCurrentReceipt(defaultCurrentReleaseReceiptPath)
	if err != nil || receipt.ReleaseRoot != currentRoot {
		t.Fatalf("explicit verify altered Current Release: %#v, %v", receipt, err)
	}
}

func TestInternalRegisterCurrentReleaseUsesManagedReceipt(t *testing.T) {
	releaseRoot := writeRemotePublishRelease(t)
	previousReceiptPath, previousNow := defaultCurrentReleaseReceiptPath, currentReleaseNow
	defer func() {
		defaultCurrentReleaseReceiptPath, currentReleaseNow = previousReceiptPath, previousNow
	}()
	defaultCurrentReleaseReceiptPath = filepath.Join(t.TempDir(), "releases", "current.yaml")
	currentReleaseNow = func() time.Time { return time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC) }
	if err := run([]string{"internal", "register-current-release", "--release", releaseRoot, "--selected-by", "eva-tool-installer"}); err != nil {
		t.Fatalf("register Current Release: %v", err)
	}
	receipt, resolved, err := release.LoadCurrentRelease(defaultCurrentReleaseReceiptPath)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.SelectedBy != "eva-tool-installer" || resolved.Root != releaseRoot {
		t.Fatalf("registered receipt=%#v resolved=%#v", receipt, resolved)
	}
	if err := run([]string{"internal", "validate-current-release", "--release", releaseRoot}); err != nil {
		t.Fatalf("validate Current Release: %v", err)
	}
	if err := run([]string{"internal", "validate-replaceable-current-release", "--release", releaseRoot}); err != nil {
		t.Fatalf("validate replaceable Current Release: %v", err)
	}
	if err := run([]string{"internal", "validate-replaceable-current-release"}); err == nil {
		t.Fatal("validate-replaceable-current-release accepted a missing --release")
	}
	if err := run([]string{"internal", "verify-installer-release", "--release", releaseRoot}); err != nil {
		t.Fatalf("verify installer Release: %v", err)
	}
	if err := run([]string{"internal", "verify-installer-release"}); err == nil {
		t.Fatal("verify-installer-release accepted a missing --release")
	}
	backup := filepath.Join(t.TempDir(), "current.yaml")
	contents, err := os.ReadFile(defaultCurrentReleaseReceiptPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, contents, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"internal", "restore-current-release", "--backup", backup}); err == nil {
		t.Fatal("restore-current-release accepted a missing --release")
	}
	if err := run([]string{"internal", "restore-current-release", "--backup", backup, "--release", releaseRoot}); err != nil {
		t.Fatalf("restore Current Release: %v", err)
	}
}

func TestRemoteCommandsResolveRegistryFromBootstrapReceipt(t *testing.T) {
	releaseRoot := writeRemotePublishRelease(t)
	previousReceiptPath := defaultRemoteBootstrapReceiptPath
	previousVerify := newRemoteVerifyService
	defer func() {
		defaultRemoteBootstrapReceiptPath = previousReceiptPath
		newRemoteVerifyService = previousVerify
	}()
	defaultRemoteBootstrapReceiptPath = filepath.Join(t.TempDir(), "harbor.yaml")
	receipt := remotecommand.HarborReceipt{SchemaVersion: "v1", ManagedBy: "eva", Registry: "harbor.example.internal:32080", Project: "eva", HarborVersion: "2.15.2", InstallRoot: "/opt/eva/harbor", DataRoot: "/var/lib/eva/harbor", Protocol: "http"}
	if err := remotecommand.WriteHarborReceipt(defaultRemoteBootstrapReceiptPath, receipt); err != nil {
		t.Fatal(err)
	}
	var received remotecommand.VerifyOptions
	newRemoteVerifyService = func() remotecommand.VerifyService {
		return remotecommand.VerifyService{VerifyFunc: func(options remotecommand.VerifyOptions) (remotecommand.VerifyResult, error) {
			received = options
			return remotecommand.VerifyResult{ReleaseVersion: options.Release.Metadata.Version, Registry: options.Registry, Project: options.Project}, nil
		}}
	}
	if err := run([]string{"remote", "verify", releaseRoot}); err != nil {
		t.Fatalf("verify using receipt: %v", err)
	}
	if received.Registry != receipt.Registry || received.Project != receipt.Project {
		t.Fatalf("verify context = %#v", received)
	}
	if err := run([]string{"remote", "verify", releaseRoot, "--registry", "other.example.internal:32080"}); err == nil {
		t.Fatal("verify accepted conflicting registry")
	}
}

func TestRemotePrepareFailsBeforeServiceWithoutManagedAWSCredentialInNonInteractiveMode(t *testing.T) {
	releaseRoot := writeRemotePublishRelease(t)
	previousReceiptPath, previousCredentialPath := defaultRemoteBootstrapReceiptPath, defaultRemoteAWSCredentialPath
	previousPrepare, previousStat := newRemotePrepareService, stdinStat
	defer func() {
		defaultRemoteBootstrapReceiptPath, defaultRemoteAWSCredentialPath = previousReceiptPath, previousCredentialPath
		newRemotePrepareService, stdinStat = previousPrepare, previousStat
	}()
	directory := t.TempDir()
	defaultRemoteBootstrapReceiptPath = filepath.Join(directory, "harbor.yaml")
	defaultRemoteAWSCredentialPath = filepath.Join(directory, "credentials", "aws_key.ini")
	receipt := remotecommand.HarborReceipt{SchemaVersion: "v1", ManagedBy: "eva", Registry: "harbor.example.internal:32080", Project: "eva", HarborVersion: "2.15.2", InstallRoot: "/opt/eva/harbor", DataRoot: "/var/lib/eva/harbor", Protocol: "http"}
	if err := remotecommand.WriteHarborReceipt(defaultRemoteBootstrapReceiptPath, receipt); err != nil {
		t.Fatal(err)
	}
	called := false
	newRemotePrepareService = func() remotecommand.PrepareService {
		return remotecommand.PrepareService{PrepareFunc: func(context.Context, remotecommand.PrepareOptions) (string, error) { called = true; return "", nil }}
	}
	stdinStat = func() (os.FileInfo, error) { return os.Stat(filepath.Join(directory, "harbor.yaml")) }
	err := run([]string{"remote", "prepare", releaseRoot})
	if err == nil || !strings.Contains(err.Error(), defaultRemoteAWSCredentialPath) || called {
		t.Fatalf("prepare error=%v called=%v", err, called)
	}
}

func replaceRemoteService(t *testing.T, factory func() remotecommand.Service) func() {
	t.Helper()
	isolateRemoteHarborReceipt(t)
	previous := newRemoteService
	newRemoteService = factory
	return func() { newRemoteService = previous }
}

func isolateRemoteHarborReceipt(t *testing.T) {
	t.Helper()
	previousHarbor, previousRelease := defaultRemoteBootstrapReceiptPath, defaultCurrentReleaseReceiptPath
	root := t.TempDir()
	defaultRemoteBootstrapReceiptPath = filepath.Join(root, "harbor.yaml")
	defaultCurrentReleaseReceiptPath = filepath.Join(root, "current.yaml")
	t.Cleanup(func() {
		defaultRemoteBootstrapReceiptPath, defaultCurrentReleaseReceiptPath = previousHarbor, previousRelease
	})
}

func writeRemotePublishRelease(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"eva-tool.tar.gz":       "tool",
		"eva-tool-installer.sh": "installer",
		"eva-infra.tar.gz":      "infra",
		"eva-solution.tar.gz":   "solution",
		"eva-offline.tar.gz":    "offline",
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	metadata := fmt.Sprintf(`version: 3.2.0
platform:
  os: %s
  arch: %s
artifacts:
  - name: eva-tool
    file: eva-tool.tar.gz
    sha256: %x
  - name: eva-tool-installer
    file: eva-tool-installer.sh
    sha256: %x
  - name: eva-infra
    file: eva-infra.tar.gz
    sha256: %x
  - name: eva-solution
    file: eva-solution.tar.gz
    sha256: %x
  - name: eva-offline
    file: eva-offline.tar.gz
    sha256: %x
`, gort.GOOS, gort.GOARCH,
		sha256.Sum256([]byte(files["eva-tool.tar.gz"])),
		sha256.Sum256([]byte(files["eva-tool-installer.sh"])),
		sha256.Sum256([]byte(files["eva-infra.tar.gz"])),
		sha256.Sum256([]byte(files["eva-solution.tar.gz"])),
		sha256.Sum256([]byte(files["eva-offline.tar.gz"])))
	if err := os.WriteFile(filepath.Join(root, "release.yaml"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := ""
	for _, name := range []string{"eva-tool.tar.gz", "eva-tool-installer.sh", "eva-infra.tar.gz", "eva-solution.tar.gz", "eva-offline.tar.gz"} {
		manifest += fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(files[name])), name)
	}
	if err := os.WriteFile(filepath.Join(root, "checksums.sha256"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestReleaseEnvironmentUsesExpectedPreparedRoot(t *testing.T) {
	resolved := release.Resolved{Root: "/tmp/eva-base-release", Metadata: release.Metadata{Version: "v3.2.0"}}
	got := releaseEnvironment(resolved)
	want := map[string]string{
		"RELEASE_DIR":     "/tmp/eva-base-release",
		"RELEASE_VERSION": "v3.2.0",
		"RELEASE_ROOT":    "/opt/eva/releases/v3.2.0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("releaseEnvironment() = %#v, want %#v", got, want)
	}

	resolved.Root = "/opt/eva/releases/v3.2.0"
	resolved.Prepared = true
	if got := releaseEnvironment(resolved)["RELEASE_ROOT"]; got != resolved.Root {
		t.Fatalf("prepared RELEASE_ROOT = %q, want %q", got, resolved.Root)
	}
}

func TestNormalizeInstallArgsKeepsRepeatableComponentFlags(t *testing.T) {
	got, err := normalizeInstallArgs([]string{
		"/releases/3.2.0", "--component", "app", "--component", "iam", "--yes",
	})
	if err != nil {
		t.Fatalf("normalizeInstallArgs() error = %v", err)
	}
	want := []string{"--component", "app", "--component", "iam", "--yes", "/releases/3.2.0"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeInstallArgs() = %v, want %v", got, want)
	}
}

func TestNormalizePlanArgsKeepsComponentFlagAfterReleasePath(t *testing.T) {
	got, err := normalizePlanArgs([]string{"/releases/3.2.0", "--component", "agent", "--save"})
	if err != nil {
		t.Fatalf("normalizePlanArgs() error = %v", err)
	}
	want := []string{"--component", "agent", "--save", "/releases/3.2.0"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizePlanArgs() = %v, want %v", got, want)
	}
}

func TestCheckComponentsUsesOnlySelectedProductSteps(t *testing.T) {
	components := checkComponents(plan.Document{Steps: []plan.Step{
		{Component: "precondition"}, {Component: "infra"}, {Component: "config"},
		{Component: "iam"}, {Component: "app"},
	}})
	want := []health.Component{
		{Name: "iam", Namespace: "eva-iam"},
		{Name: "app", Namespace: "eva-app"},
	}
	if !reflect.DeepEqual(components, want) {
		t.Fatalf("checkComponents() = %#v, want %#v", components, want)
	}
}

func TestGPUPreflightHelpAndCommandRouting(t *testing.T) {
	output := captureRemoteTargetStdout(t, func() error { return run([]string{"preflight", "--help"}) })
	if !strings.Contains(output, "eva preflight gpu [--config") || !strings.Contains(output, "applies missing driver/MIG configuration") || !strings.Contains(output, "no extra confirmation") {
		t.Fatalf("GPU preflight help does not describe target preparation: %s", output)
	}
	if err := run([]string{"preflight", "gpu", "--help"}); err != nil {
		t.Fatalf("GPU preflight help failed: %v", err)
	}
	if err := run([]string{"gpu", "prepare"}); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatal("GPU preparation must be exposed only through preflight gpu")
	}
	if err := run([]string{"preflight", "unknown"}); err == nil {
		t.Fatal("unknown preflight subcommand was accepted")
	}
}

func TestShellEnvironmentPrependsRuntimeAndWorkspace(t *testing.T) {
	runtimeRoot := writeShellRuntime(t)
	resolvedRuntime, err := runtime.Resolve(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	workspaceRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspaceRoot, "site-values"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceRoot, "site-values", "site.yaml"), []byte("site:\n  id: customer-a\nrepository:\n  mode: online\ncomponents:\n  app: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	environment, err := shellEnvironment([]string{"PATH=/usr/bin", "KEEP=value", "ANSIBLE_COLLECTIONS_PATH=/operator/collections"}, resolvedRuntime, "", workspaceRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	values := environmentMap(environment)
	if values["EVA_RUNTIME_ROOT"] != resolvedRuntime.Root || values["EVA_SITE_ID"] != "customer-a" || values["EVA_WORKSPACE_ROOT"] != workspaceRoot || values["KEEP"] != "value" {
		t.Fatalf("shell environment = %#v", values)
	}
	wantCollectionPath := resolvedRuntime.CollectionPath() + string(os.PathListSeparator) + "/operator/collections"
	if values["ANSIBLE_COLLECTIONS_PATH"] != wantCollectionPath {
		t.Fatalf("ANSIBLE_COLLECTIONS_PATH = %q, want %q", values["ANSIBLE_COLLECTIONS_PATH"], wantCollectionPath)
	}
	for _, directory := range resolvedRuntime.ToolDirectories() {
		if !strings.Contains(values["PATH"], directory) {
			t.Fatalf("PATH = %q, missing %q", values["PATH"], directory)
		}
	}
	if !strings.HasSuffix(values["PATH"], string(os.PathListSeparator)+"/usr/bin") {
		t.Fatalf("PATH = %q, want original PATH last", values["PATH"])
	}
}

func TestRunRetryClonesLatestFailedOperationAndAppliesIt(t *testing.T) {
	oldCheck := checkLocalHarborReady
	t.Cleanup(func() { checkLocalHarborReady = oldCheck })
	checkLocalHarborReady = func(context.Context, string) error { return nil }
	stateRoot := t.TempDir()
	workspaceRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspaceRoot, "inventory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceRoot, "inventory", "inventory.ini"), []byte("[local]\nlocalhost ansible_connection=local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	releaseRoot := t.TempDir()
	playbook := filepath.Join(releaseRoot, "src", "infra", "playbooks", "site_infra.yaml")
	if err := os.MkdirAll(filepath.Dir(playbook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(playbook, []byte("---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(releaseRoot, "ansible.cfg"), []byte("[defaults]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runtimeRoot := writeRetryRuntime(t)
	source, err := operation.Create(stateRoot, plan.Document{
		SchemaVersion: plan.SchemaVersion, SiteID: "customer-a", Workspace: workspaceRoot,
		ReleaseVersion: "3.2.0", ReleaseRoot: releaseRoot, RepositoryMode: "local_repository",
		Steps: []plan.Step{{Component: "infra", Playbook: "src/infra/playbooks/site_infra.yaml"}},
	}, time.Date(2026, 9, 12, 1, 2, 3, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	source.Status = operation.Failed
	if err := operation.Update(stateRoot, source); err != nil {
		t.Fatal(err)
	}
	if err := runRetry([]string{
		"--yes", "--state-root", stateRoot, "--log-root", t.TempDir(), "--runtime-root", runtimeRoot,
	}); err != nil {
		t.Fatalf("runRetry() error = %v", err)
	}
	loadedSource, err := operation.Load(stateRoot, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedSource.Status != operation.Failed || loadedSource.RetryOperationID == "" {
		t.Fatalf("source after retry = %#v", loadedSource)
	}
	retry, err := operation.Load(stateRoot, loadedSource.RetryOperationID)
	if err != nil {
		t.Fatal(err)
	}
	if retry.Status != operation.Succeeded || retry.SourceOperationID != source.ID {
		t.Fatalf("retry operation = %#v", retry)
	}
}

func TestInternalAPTRepairWorksWithoutInteractiveApproval(t *testing.T) {
	previousService := newAPTService
	t.Cleanup(func() { newAPTService = previousService })
	previousStdinStat := stdinStat
	t.Cleanup(func() { stdinStat = previousStdinStat })
	stdinStat = func() (os.FileInfo, error) {
		t.Fatal("automatic installation repair requested interactive approval")
		return nil, nil
	}
	updates := 0
	newAPTService = func() apt.Service {
		return apt.Service{
			Fetch: func(string) ([]byte, error) { return []byte("official key fixture"), nil },
			Run: func(command apt.Command) (apt.Result, error) {
				switch command.Name {
				case "apt-get":
					updates++
					if updates == 1 {
						return apt.Result{ExitCode: 100, Output: "Err: https://pkg.jenkins.io/debian-stable binary/ Release\nNO_PUBKEY 7198F4B714ABFC68\n"}, nil
					}
				case "test":
					return apt.Result{ExitCode: 1}, nil
				case "gpg":
					return apt.Result{Output: "fpr:::::::::5E386EADB55F01504CAE8BCF7198F4B714ABFC68:\n"}, nil
				}
				return apt.Result{}, nil
			},
		}
	}
	output := captureRemoteTargetStdout(t, func() error { return runInternal([]string{"ensure-apt-repositories"}) })
	if updates != 2 || strings.TrimSpace(output) != `{"changed":true}` {
		t.Fatalf("target repair did not revalidate or report changes: updates=%d output=%s", updates, output)
	}
	if err := runInternal([]string{"ensure-apt-repositories", "--release", "/unused"}); err == nil {
		t.Fatal("automatic repair accepted unrelated internal command arguments")
	}
}

func TestOfflineRepositoryModeAcceptsWorkspaceAndAnsibleModes(t *testing.T) {
	for _, repositoryMode := range []string{
		"remote",
		"local",
		"remote_repository",
		"local_repository",
	} {
		if !offlineRepositoryMode(repositoryMode) {
			t.Fatalf("offlineRepositoryMode(%q) = false", repositoryMode)
		}
	}
	for _, repositoryMode := range []string{"online", "online_repository", "cloud", "cloud_repository"} {
		if offlineRepositoryMode(repositoryMode) {
			t.Fatalf("offlineRepositoryMode(%q) = true", repositoryMode)
		}
	}
}

func TestMaterializedRemoteCacheOnlyUsesRemoteRepository(t *testing.T) {
	previous := materializeRemotePayload
	defer func() { materializeRemotePayload = previous }()
	calls := 0
	materializeRemotePayload = func(resolved release.Resolved, registry, project, artifactRoot string, _ io.Writer) (string, error) {
		calls++
		if registry != "harbor.example.internal:32080" || project != "eva" || artifactRoot != "" {
			t.Fatalf("materialize arguments = %q, %q, %q", registry, project, artifactRoot)
		}
		return "/var/lib/eva/artifacts/remote/3.2.0/identity/cache", nil
	}
	resolved := release.Resolved{Metadata: release.Metadata{Version: "3.2.0"}}
	remoteWorkspace := workspace.Resolved{}
	remoteWorkspace.Config.Repository.Mode = "remote"
	remoteWorkspace.Config.Repository.Registry = "harbor.example.internal:32080"
	remoteWorkspace.Config.Repository.Project = "eva"
	cache, err := materializedRemoteCache(resolved, remoteWorkspace)
	if err != nil || cache == "" || calls != 1 {
		t.Fatalf("remote materialization = %q, %v, calls=%d", cache, err, calls)
	}
	for _, mode := range []string{"online", "local", "cloud", "cloud_repository"} {
		workspaceResolved := remoteWorkspace
		workspaceResolved.Config.Repository.Mode = mode
		cache, err := materializedRemoteCache(resolved, workspaceResolved)
		if err != nil || cache != "" || calls != 1 {
			t.Fatalf("%s materialization = %q, %v, calls=%d", mode, cache, err, calls)
		}
	}
}

func TestEnsureInstallRuntimeReusesExistingRuntimeAcrossRepositoryModes(t *testing.T) {
	root := writeShellRuntime(t)
	// No offline payload is provided: a valid existing Runtime must be enough,
	// including when a former Remote target changes to Online.
	resolvedRelease := release.Resolved{Prepared: true, Metadata: release.Metadata{Version: "new-release"}}
	for _, mode := range []string{"online", "remote", "local", "online_repository", "remote_repository", "local_repository", "cloud", "cloud_repository"} {
		t.Run(mode, func(t *testing.T) {
			if err := ensureInstallRuntime(root, resolvedRelease, mode); err != nil {
				t.Fatalf("existing Runtime must be reusable for %s: %v", mode, err)
			}
			resolved, err := runtime.Resolve(root)
			if err != nil || resolved.Descriptor.Version != "3.2.0" {
				t.Fatalf("existing Runtime changed: version=%s, error=%v", resolved.Descriptor.Version, err)
			}
		})
	}
}

func TestEnsureInstallRuntimeFailsClosedForPreparedRemoteRelease(t *testing.T) {
	releaseResolved := release.Resolved{
		Prepared: true,
		Metadata: release.Metadata{
			Version: "3.2.0",
		},
	}
	err := ensureInstallRuntime(
		filepath.Join(t.TempDir(), "runtime"),
		releaseResolved,
		"remote",
	)
	if err == nil ||
		!strings.Contains(err.Error(), "original Release") {
		t.Fatalf("ensureInstallRuntime() error = %v", err)
	}
}

func writeShellRuntime(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	tools := map[string]string{
		"ansible-playbook": "venv/bin/ansible-playbook", "helm": "bin/helm", "kubectl": "bin/kubectl", "kustomize": "bin/kustomize", "oras": "bin/oras",
	}
	for _, path := range tools {
		fullPath := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	contents := "schema_version: v1\nversion: 3.2.0\ntools:\n"
	for name, path := range tools {
		contents += "  " + name + ": " + path + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, "runtime.yaml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeRetryRuntime(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	tools := map[string]string{
		"ansible-playbook": "venv/bin/ansible-playbook", "helm": "bin/helm", "kubectl": "bin/kubectl", "kustomize": "bin/kustomize", "oras": "bin/oras",
	}
	for _, path := range tools {
		fullPath := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	contents := "schema_version: v1\nversion: 3.2.0\ntools:\n"
	for name, path := range tools {
		contents += "  " + name + ": " + path + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, "runtime.yaml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func environmentMap(environment []string) map[string]string {
	values := make(map[string]string, len(environment))
	for _, entry := range environment {
		name, value, found := strings.Cut(entry, "=")
		if found {
			values[name] = value
		}
	}
	return values
}

func TestRemoteTargetListShowsAddressesWithoutCredentials(t *testing.T) {
	previousRegistry, previousCredential, previousUID := remoteTargetRegistryRoot, remoteTargetCredentialRoot, remoteTargetEffectiveUID
	t.Cleanup(func() {
		remoteTargetRegistryRoot, remoteTargetCredentialRoot, remoteTargetEffectiveUID = previousRegistry, previousCredential, previousUID
	})
	remoteTargetRegistryRoot = filepath.Join(t.TempDir(), "targets")
	remoteTargetCredentialRoot = filepath.Join(t.TempDir(), "credentials")
	remoteTargetEffectiveUID = func() int { return 0 }
	empty := captureRemoteTargetStdout(t, func() error { return run([]string{"remote", "target", "list"}) })
	if !strings.Contains(empty, "No Remote Targets are registered.") {
		t.Fatalf("empty list output = %q", empty)
	}
	config := remotecommand.TargetConfiguration{SchemaVersion: "v1", Name: "site-mg-c", Host: "10.159.57.20", Port: 2222, User: "eva", Authentication: remotecommand.TargetAuthentication{Method: "password", CredentialRef: "site-mg-c"}, Sudo: remotecommand.TargetAuthentication{Method: "password", CredentialRef: "site-mg-c"}, HostKey: remotecommand.TargetHostKey{Algorithm: "ssh-ed25519", Fingerprint: "SHA256:abcdefghijklmnopqrstuvwxyz0123456789"}}
	if err := remotecommand.NewTargetStore(remoteTargetRegistryRoot, remoteTargetCredentialRoot).Write(config, remotecommand.TargetCredential{SchemaVersion: "v1", SSHPassword: "ssh-secret", SudoPassword: "sudo-secret"}); err != nil {
		t.Fatal(err)
	}
	output := captureRemoteTargetStdout(t, func() error { return run([]string{"remote", "target", "list"}) })
	if !strings.Contains(output, "NAME") || !strings.Contains(output, "site-mg-c") || !strings.Contains(output, "10.159.57.20") || !strings.Contains(output, "2222") || !strings.Contains(output, "ok") {
		t.Fatalf("list output = %q", output)
	}
	if strings.Contains(output, "secret") {
		t.Fatalf("list output leaked a credential: %q", output)
	}
	if err := run([]string{"remote", "target", "list", "extra"}); err == nil {
		t.Fatal("target list accepted an extra argument")
	}
	remoteTargetEffectiveUID = func() int { return 1000 }
	if err := run([]string{"remote", "target", "list"}); err == nil {
		t.Fatal("target list ran without root")
	}
}

func TestRemoteTargetAddRejectsExistingNameBeforePrompting(t *testing.T) {
	previousRegistry, previousCredential, previousUID, previousStat := remoteTargetRegistryRoot, remoteTargetCredentialRoot, remoteTargetEffectiveUID, stdinStat
	t.Cleanup(func() {
		remoteTargetRegistryRoot, remoteTargetCredentialRoot, remoteTargetEffectiveUID, stdinStat = previousRegistry, previousCredential, previousUID, previousStat
	})
	remoteTargetRegistryRoot = filepath.Join(t.TempDir(), "targets")
	remoteTargetCredentialRoot = filepath.Join(t.TempDir(), "credentials")
	remoteTargetEffectiveUID = func() int { return 0 }
	stdinStat = func() (os.FileInfo, error) { return fakeCharDeviceInfo{}, nil }
	config := remotecommand.TargetConfiguration{SchemaVersion: "v1", Name: "site-mg-c", Host: "10.159.57.20", Port: 22, User: "eva", Authentication: remotecommand.TargetAuthentication{Method: "password", CredentialRef: "site-mg-c"}, Sudo: remotecommand.TargetAuthentication{Method: "password", CredentialRef: "site-mg-c"}, HostKey: remotecommand.TargetHostKey{Algorithm: "ssh-ed25519", Fingerprint: "SHA256:abcdefghijklmnopqrstuvwxyz0123456789"}}
	store := remotecommand.NewTargetStore(remoteTargetRegistryRoot, remoteTargetCredentialRoot)
	if err := store.Write(config, remotecommand.TargetCredential{SchemaVersion: "v1", SSHPassword: "ssh-secret", SudoPassword: "sudo-secret"}); err != nil {
		t.Fatal(err)
	}
	configPath, _ := store.ConfigPath("site-mg-c")
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	err = run([]string{"remote", "target", "add", "site-mg-c"})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate add error = %v", err)
	}
	after, readErr := os.ReadFile(configPath)
	if readErr != nil || string(after) != string(before) {
		t.Fatalf("duplicate add changed the existing Target: %q, %v", after, readErr)
	}
	if _, _, err := store.Load("site-mg-c"); err != nil {
		t.Fatalf("existing Target became unusable after duplicate add: %v", err)
	}
}

type fakeCharDeviceInfo struct{ os.FileInfo }

func (fakeCharDeviceInfo) Mode() os.FileMode { return os.ModeDevice | os.ModeCharDevice | 0o620 }

func captureRemoteTargetStdout(t *testing.T, action func() error) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	os.Stdout = writer
	runErr := action()
	os.Stdout = previous
	writer.Close()
	contents, readErr := io.ReadAll(reader)
	if runErr != nil || readErr != nil {
		t.Fatalf("action error = %v, read error = %v", runErr, readErr)
	}
	return string(contents)
}

func TestRemoteTargetRemoveRequiresConfirmationAndRoot(t *testing.T) {
	previousRegistry, previousCredential, previousUID, previousStat := remoteTargetRegistryRoot, remoteTargetCredentialRoot, remoteTargetEffectiveUID, stdinStat
	t.Cleanup(func() {
		remoteTargetRegistryRoot, remoteTargetCredentialRoot, remoteTargetEffectiveUID, stdinStat = previousRegistry, previousCredential, previousUID, previousStat
	})
	remoteTargetRegistryRoot = filepath.Join(t.TempDir(), "targets")
	remoteTargetCredentialRoot = filepath.Join(t.TempDir(), "credentials")
	remoteTargetEffectiveUID = func() int { return 0 }
	config := remotecommand.TargetConfiguration{SchemaVersion: "v1", Name: "site-mg-x", Host: "10.159.56.197", Port: 22, User: "eva", Authentication: remotecommand.TargetAuthentication{Method: "password", CredentialRef: "site-mg-x"}, Sudo: remotecommand.TargetAuthentication{Method: "password", CredentialRef: "site-mg-x"}, HostKey: remotecommand.TargetHostKey{Algorithm: "ssh-ed25519", Fingerprint: "SHA256:abcdefghijklmnopqrstuvwxyz0123456789"}}
	store := remotecommand.NewTargetStore(remoteTargetRegistryRoot, remoteTargetCredentialRoot)
	if err := store.Write(config, remotecommand.TargetCredential{SchemaVersion: "v1", SSHPassword: "ssh-secret", SudoPassword: "sudo-secret"}); err != nil {
		t.Fatal(err)
	}
	stdinStat = func() (os.FileInfo, error) { return os.Stat(remoteTargetRegistryRoot) }
	if err := run([]string{"remote", "target", "remove", "site-mg-x"}); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("non-interactive remove without --yes error = %v", err)
	}
	for _, arguments := range [][]string{{"remote", "target", "remove"}, {"remote", "target", "remove", "site-mg-x", "--force"}, {"remote", "target", "remove", "../x", "--yes"}} {
		if err := run(arguments); err == nil {
			t.Fatalf("run(%q) succeeded", arguments)
		}
	}
	remoteTargetEffectiveUID = func() int { return 1000 }
	if err := run([]string{"remote", "target", "remove", "site-mg-x", "--yes"}); err == nil {
		t.Fatal("remove ran without root")
	}
	if _, _, err := store.Load("site-mg-x"); err != nil {
		t.Fatalf("rejected removals changed the Target: %v", err)
	}
	remoteTargetEffectiveUID = func() int { return 0 }
	output := captureRemoteTargetStdout(t, func() error { return run([]string{"remote", "target", "remove", "site-mg-x", "--yes"}) })
	if !strings.Contains(output, "Remote Target removed: site-mg-x") {
		t.Fatalf("remove output = %q", output)
	}
	listed := captureRemoteTargetStdout(t, func() error { return run([]string{"remote", "target", "list"}) })
	if !strings.Contains(listed, "No Remote Targets are registered.") {
		t.Fatalf("Target still listed after removal: %q", listed)
	}
	if err := run([]string{"remote", "target", "remove", "site-mg-x", "--yes"}); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("removing a missing Target error = %v", err)
	}
}

// Regression: preflight argocd resolved the Release from the working
// directory, so on a Remote Target it ignored the published Current Release,
// and it never supplied the Remote Runtime its Ansible precondition needs.
func TestArgoCDPreflightUsesCurrentReleaseAndRemoteRuntime(t *testing.T) {
	releaseRoot := writePreparableRelease(t)
	previousReceipt, previousBootstrap, previousPrecondition, previousPrepare := defaultCurrentReleaseReceiptPath, bootstrapRemoteRuntime, runArgoCDPrecondition, newArgoCDPreflight
	t.Cleanup(func() {
		defaultCurrentReleaseReceiptPath, bootstrapRemoteRuntime, runArgoCDPrecondition, newArgoCDPreflight = previousReceipt, previousBootstrap, previousPrecondition, previousPrepare
	})
	defaultCurrentReleaseReceiptPath = filepath.Join(t.TempDir(), "releases", "current.yaml")
	resolved, err := release.Resolve(releaseRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := release.WriteCurrentReceipt(defaultCurrentReleaseReceiptPath, resolved, "eva-tool-installer", time.Now()); err != nil {
		t.Fatal(err)
	}
	workspaceRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspaceRoot, "site-values"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceRoot, "site-values", "site.yaml"), []byte("site:\n  id: site-mg-d\nrepository:\n  mode: remote\n  registry: 10.159.57.172:32080\n  project: eva\ncomponents:\n  app: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	previousDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previousDirectory) })

	var bootstrapped []string
	prepared := false
	bootstrapRemoteRuntime = func(resolved release.Resolved, registry, project, root string) (runtime.Resolved, error) {
		if !prepared {
			t.Fatal("Runtime started before management input")
		}
		bootstrapped = append(bootstrapped, resolved.Root+"|"+registry+"|"+project)
		return runtime.Resolved{Root: root}, nil
	}
	var preconditionRelease string
	runArgoCDPrecondition = func(_ apply.Options, document plan.Document) (string, error) {
		preconditionRelease = document.ReleaseVersion
		return "/prepared", nil
	}
	handoffCalled := false
	newArgoCDPreflight = func() (argoCDPreflightSession, error) {
		prepared = true
		return &testArgoCDPreflightSession{run: func(plan.Document, string) error { handoffCalled = true; return nil }}, nil
	}
	installRoot := t.TempDir()
	missingRuntime := filepath.Join(t.TempDir(), "runtime")
	if err := run([]string{"preflight", "argocd", "--workspace", workspaceRoot, "--install-root", installRoot, "--runtime-root", missingRuntime}); err != nil {
		t.Fatalf("preflight argocd: %v", err)
	}
	if want := releaseRoot + "|10.159.57.172:32080|eva"; len(bootstrapped) != 1 || bootstrapped[0] != want {
		t.Fatalf("Remote Runtime bootstrap = %q, want [%q]", bootstrapped, want)
	}
	if preconditionRelease != resolved.Metadata.Version || !handoffCalled {
		t.Fatalf("precondition release=%q handoff=%v", preconditionRelease, handoffCalled)
	}
	if _, err := os.Stat(filepath.Join(installRoot, resolved.Metadata.Version)); err != nil {
		t.Fatalf("Current Release was not prepared: %v", err)
	}

	bootstrapped = nil
	if err := run([]string{"preflight", "argocd", "--workspace", workspaceRoot, "--install-root", installRoot, "--runtime-root", writeRetryRuntime(t)}); err != nil {
		t.Fatalf("preflight argocd with an existing Runtime: %v", err)
	}
	if len(bootstrapped) != 0 {
		t.Fatalf("existing Runtime was bootstrapped again: %q", bootstrapped)
	}
}

// writePreparableRelease writes an original Release whose infra and solution
// artifacts are real archives, so release.Prepare can extract it.
func writePreparableRelease(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	archive := func(entries map[string]string) string {
		var buffer bytes.Buffer
		compressed := gzip.NewWriter(&buffer)
		writer := tar.NewWriter(compressed)
		for name, contents := range entries {
			if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(contents)), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write([]byte(contents)); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := compressed.Close(); err != nil {
			t.Fatal(err)
		}
		return buffer.String()
	}
	files := map[string]string{
		"eva-tool.tar.gz":       "tool",
		"eva-tool-installer.sh": "installer",
		"eva-infra.tar.gz": archive(map[string]string{
			"ansible.cfg":                                "[defaults]\n",
			"src/playbook-preflight.yaml":                "---\n",
			"src/playbook-vars.yaml":                     "---\n",
			"src/infra/playbooks/site_precondition.yaml": "---\n",
			"src/infra/playbooks/site_infra.yaml":        "---\n",
			"src/infra/playbooks/site_gpu_prepare.yaml":  "---\n",
		}),
		"eva-solution.tar.gz": archive(map[string]string{"src/solution/playbooks/site_eva_app.yaml": "---\n"}),
	}
	metadata := fmt.Sprintf("version: 3.2.0\nplatform:\n  os: %s\n  arch: %s\nartifacts:\n", gort.GOOS, gort.GOARCH)
	checksums := ""
	for _, artifact := range []struct{ name, file string }{{"eva-tool", "eva-tool.tar.gz"}, {"eva-tool-installer", "eva-tool-installer.sh"}, {"eva-infra", "eva-infra.tar.gz"}, {"eva-solution", "eva-solution.tar.gz"}} {
		contents := files[artifact.file]
		if err := os.WriteFile(filepath.Join(root, artifact.file), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(contents)))
		metadata += "  - name: " + artifact.name + "\n    file: " + artifact.file + "\n    sha256: " + digest + "\n"
		checksums += digest + "  " + artifact.file + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, "release.yaml"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "checksums.sha256"), []byte(checksums), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

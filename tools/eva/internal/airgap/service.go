// Package airgap prepares transportable Local repository assets on an online
// host. It does not deploy Harbor or publish anything to a customer repository.
package airgap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"eva-deployer/tools/eva/internal/release"
	"eva-deployer/tools/eva/internal/remote"
	managedruntime "eva-deployer/tools/eva/internal/runtime"
	"gopkg.in/yaml.v3"
)

type Options struct {
	Release             release.Resolved
	Output              string
	VLLMProfile         string
	DriverPackage       string
	TargetKernel        string
	DisplayModeSelector string
	AWSCredential       remote.AWSCredential
	Stdout              io.Writer
}

// Service boundaries allow complete pipeline tests without touching Docker,
// apt, the managed Runtime, internet sources or customer repositories.
type Service struct {
	RuntimeRoot    string
	LogRoot        string
	Preflight      func(context.Context) error
	ResolveBackend func(string) (string, error)
	Run            remote.ProcessRunner
	EnsureRuntime  func(string) (managedruntime.Resolved, error)
	ExportRuntime  func(string, string) error
	ValidateAssets func(string) error
}

const DefaultLogRoot = "/var/log/eva/airgap-prepare"

func NewService() Service {
	return Service{
		RuntimeRoot:    managedruntime.DefaultRoot,
		LogRoot:        DefaultLogRoot,
		Preflight:      preflight,
		ResolveBackend: remote.ResolveBackend,
		Run:            runProcess,
		EnsureRuntime:  ensureRuntime,
		ExportRuntime:  remote.ExportRuntimeArchive,
		ValidateAssets: validateAssets,
	}
}

var driverPackagePattern = regexp.MustCompile(`^nvidia-driver-[0-9]+(-open)?$`)
var targetKernelPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+[a-zA-Z0-9.-]*$`)
var imagePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@-]*$`)

// Select against the target profile, never the preparation host GPU.
func DefaultDriverPackage(profile string) string {
	if strings.HasPrefix(profile, "PRO5000") || strings.HasPrefix(profile, "PRO6000") {
		return "nvidia-driver-580-open"
	}
	return "nvidia-driver-580"
}

func ValidateOptions(options Options) error {
	if options.Output == "" || !strings.HasSuffix(options.Output, ".tar.gz") {
		return errors.New("Airgap Bundle output must be a .tar.gz file")
	}
	switch options.VLLMProfile {
	case "A6000x1", "L40sx1", "L40sx2", "PRO5000-72GBx2", "PRO5000x3", "PRO6000x1", "PRO6000-MIGx4":
	default:
		return errors.New("--vllm-profile must be A6000x1, L40sx1, L40sx2, PRO5000-72GBx2, PRO5000x3, PRO6000x1 or PRO6000-MIGx4")
	}
	if !driverPackagePattern.MatchString(options.DriverPackage) {
		return errors.New("--driver-package must be nvidia-driver-NNN or nvidia-driver-NNN-open")
	}
	if DefaultDriverPackage(options.VLLMProfile) == "nvidia-driver-580-open" && options.DriverPackage != "nvidia-driver-580-open" {
		return errors.New("this Release supports Blackwell PRO5000/PRO6000 with nvidia-driver-580-open; other branches require separate qualification")
	}
	if !targetKernelPattern.MatchString(options.TargetKernel) {
		return errors.New("--target-kernel is required: specify the target server's exact uname -r (not the preparation host kernel)")
	}
	if _, err := os.Lstat(options.Output); err == nil {
		return fmt.Errorf("Airgap Bundle output already exists: %s; choose a new path with --output", options.Output)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if options.DisplayModeSelector != "" {
		file, err := openArchiveSource(options.DisplayModeSelector, nil)
		if err != nil {
			return fmt.Errorf("approved Display Mode Selector archive: %w", err)
		}
		file.Close()
	}
	return nil
}

func (service Service) Prepare(ctx context.Context, options Options) (string, error) {
	if err := ValidateOptions(options); err != nil {
		return "", err
	}
	if service.Preflight == nil || service.Run == nil || service.ResolveBackend == nil || service.EnsureRuntime == nil || service.ExportRuntime == nil || service.ValidateAssets == nil {
		return "", errors.New("Airgap preparation service is not configured")
	}
	if options.Stdout == nil {
		options.Stdout = io.Discard
	}
	if err := release.ValidateRemotePreparationInput(options.Release); err != nil {
		return "", fmt.Errorf("Airgap preparation requires an original Release: %w", err)
	}
	verified, err := release.Resolve(options.Release.Root)
	if err != nil {
		return "", fmt.Errorf("verify original Release before preparation: %w", err)
	}
	options.Release = verified
	if err := release.ValidateRemotePreparationInput(options.Release); err != nil {
		return "", fmt.Errorf("Airgap preparation requires a verified original Release: %w", err)
	}
	sourceMetadata, err := os.ReadFile(verified.MetadataPath)
	if err != nil {
		return "", err
	}
	sourceDigest := sha256.Sum256(sourceMetadata)
	if options.AWSCredential.AccessKeyID == "" || options.AWSCredential.SecretAccessKey == "" || options.AWSCredential.Region == "" {
		return "", errors.New("AWS credential is required for Airgap preparation")
	}
	if err := service.Preflight(ctx); err != nil {
		return "", err
	}
	output, err := filepath.Abs(options.Output)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(filepath.Dir(output), ".eva-airgap-prepare-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	// Staging, credentials and Docker authentication are never placed below cache.
	cache := filepath.Join(work, "cache")
	for _, name := range []string{"cache", "home", "docker-auth", "tmp"} {
		if err := os.Mkdir(filepath.Join(work, name), 0o700); err != nil {
			return "", err
		}
	}
	prepared, err := release.Prepare(options.Release, filepath.Join(work, "releases"))
	if err != nil {
		return "", err
	}
	infraCatalog := filepath.Join(prepared.Root, "src/infra/version.yaml")
	solutionCatalog := filepath.Join(prepared.Root, "src/solution/version.yaml")
	for _, file := range []string{infraCatalog, solutionCatalog} {
		if err := requireNonempty(file); err != nil {
			return "", err
		}
	}
	vllmFile, err := vllmValuesFile(solutionCatalog, options.VLLMProfile)
	if err != nil {
		return "", err
	}
	fmt.Fprintln(options.Stdout, "[INFO] Preparing managed Runtime (online bootstrap if absent or empty)")
	rt, err := service.EnsureRuntime(service.RuntimeRoot)
	if err != nil {
		return "", fmt.Errorf("prepare managed Runtime: %w", err)
	}
	env := preparationEnvironment(work, cache, infraCatalog, solutionCatalog, rt, options, vllmFile)
	if options.DisplayModeSelector != "" {
		asset, err := filepath.Abs(options.DisplayModeSelector)
		if err != nil {
			return "", err
		}
		env["DISPLAY_MODE_SELECTOR_ZIP_PATH"] = asset
	}
	logs, err := preparationLogs(service.LogRoot)
	if err != nil {
		return "", fmt.Errorf("prepare private Airgap logs: %w", err)
	}
	fmt.Fprintf(options.Stdout, "[INFO] preparation_logs=%s\n", logs)
	steps := []string{
		"scripts/download/download_offline_assets.sh",
		"scripts/download/download_python_venv_debs.sh",
		"scripts/install/setup_harbor.sh",
		"scripts/download/download_eva_images.sh",
		"scripts/download/download_infra_images.sh",
		"scripts/download/download_n8n_images.sh",
		"scripts/download/download_eva_models.sh",
		"scripts/download/download_qdrant_snapshots.sh",
		"scripts/download/download_vision_models.sh",
	}
	for _, step := range steps {
		backend, err := service.ResolveBackend(step)
		if err != nil {
			return "", err
		}
		args := []string{}
		if step == "scripts/install/setup_harbor.sh" {
			args = []string{"--download-only"}
		}
		fmt.Fprintf(options.Stdout, "[INFO] %s\n", filepath.Base(step))
		// Backend output can contain upstream rendered values or authentication
		// diagnostics. Keep it in protected logs outside staging and the Bundle;
		// failed preparation must not delete the only evidence of its cause.
		logPath := filepath.Join(logs, filepath.Base(step)+".log")
		log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", fmt.Errorf("open private Airgap step log: %w", err)
		}
		runErr := service.Run(ctx, remote.ProcessOptions{Path: backend, Args: args, Dir: work, Env: env, Streams: remote.Streams{Stdout: log, Stderr: log}})
		if runErr != nil {
			fmt.Fprintf(log, "\n[ERROR] backend execution failed: %v\n", runErr)
		}
		var imageErr error
		switch step {
		case "scripts/download/download_eva_images.sh":
			imageErr = remote.ValidateImageLists(cache, "images-all.txt", "images-pulled.txt", "images-missing.txt")
		case "scripts/download/download_infra_images.sh":
			imageErr = remote.ValidateImageLists(cache, "infra-images-all.txt", "infra-images-pulled.txt", "infra-images-missing.txt")
		}
		if imageErr != nil {
			fmt.Fprintf(log, "\n[ERROR] image download validation: %v\n", imageErr)
		}
		closeErr := log.Close()
		if runErr != nil {
			var missing *remote.MissingImagesError
			if errors.As(imageErr, &missing) {
				return "", fmt.Errorf("Airgap preparation stopped at %s: %w; inspect private log: %s; no Bundle was published", filepath.Base(step), missing, logPath)
			}
			return "", fmt.Errorf("Airgap preparation stopped at %s; inspect private log: %s; no Bundle was published", filepath.Base(step), logPath)
		}
		if closeErr != nil {
			return "", fmt.Errorf("close private Airgap step log: %w", closeErr)
		}
		if imageErr != nil {
			return "", fmt.Errorf("Airgap preparation stopped at %s: %w; inspect private log: %s; no Bundle was published", filepath.Base(step), imageErr, logPath)
		}
	}
	if err := service.ValidateAssets(cache); err != nil {
		return "", fmt.Errorf("validate downloaded assets: %w", err)
	}
	if err := validateDriverManifest(cache, options); err != nil {
		return "", err
	}
	for _, repository := range []string{"nvidia/nvidia-driver-repo.tar.gz", "cuda/cuda-toolkit-12-8-repo.tar.gz"} {
		if err := validateRepositoryChecksum(filepath.Join(cache, repository)); err != nil {
			return "", err
		}
	}
	if options.DisplayModeSelector != "" {
		if err := requireNonempty(filepath.Join(cache, "display_mode_selector/mode_selector_1.72.0/linux/x64/displaymodeselector")); err != nil {
			return "", err
		}
	}
	images, err := transportImageList(cache)
	if err != nil {
		return "", err
	}
	imageArchive := filepath.Join(cache, "images/eva-images.tar")
	fmt.Fprintln(options.Stdout, "[INFO] Exporting and verifying linux/amd64 image layers")
	// Both the Docker-load payload and the k3s/containerd-import payload must
	// select and verify the same target platform, regardless of the host store.
	for _, export := range []struct {
		archive string
		images  []string
	}{
		{imageArchive, images},
		{filepath.Join(cache, "images/k3s-images.tar"), []string{env["K3S_PAUSE_IMAGE"]}},
	} {
		logPath := filepath.Join(logs, filepath.Base(export.archive)+".docker-save.log")
		log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", fmt.Errorf("open private Docker export log: %w", err)
		}
		fmt.Fprintf(log, "[INFO] exporting images:\n%s\n", strings.Join(export.images, "\n"))
		exportErr := saveDockerImages(ctx, service.Run, remote.ProcessOptions{Dir: work, Env: env, Streams: remote.Streams{Stderr: log}}, export.archive, export.images)
		closeErr := log.Close()
		if exportErr != nil {
			return "", fmt.Errorf("export %s: %w; inspect private log: %s", filepath.Base(export.archive), exportErr, logPath)
		}
		if closeErr != nil {
			return "", fmt.Errorf("close private Docker export log: %w", closeErr)
		}
		if err := validateDockerArchive(export.archive, export.images); err != nil {
			return "", fmt.Errorf("Docker transport archive %s is incomplete or unsupported: %w", filepath.Base(export.archive), err)
		}
	}
	if err := os.WriteFile(filepath.Join(cache, "images/airgap-images.txt"), []byte(strings.Join(images, "\n")+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := writePreparationReport(cache, options, infraCatalog, solutionCatalog); err != nil {
		return "", err
	}
	runtimeArchive := filepath.Join(work, "runtime.tar.gz")
	if err := service.ExportRuntime(rt.Root, runtimeArchive); err != nil {
		return "", err
	}
	offline := filepath.Join(work, "offline.tar.gz")
	fmt.Fprintln(options.Stdout, "[INFO] Packaging Runtime, cache, models, snapshots and image archive")
	if err := buildOfflineArchive(runtimeArchive, cache, offline); err != nil {
		return "", err
	}
	// Validate real offline relocation before exposing the completed result.
	if _, err := managedruntime.BootstrapOffline(offline, filepath.Join(work, "runtime-check")); err != nil {
		return "", fmt.Errorf("validate offline Runtime: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	currentMetadata, err := os.ReadFile(verified.MetadataPath)
	if err != nil || sha256.Sum256(currentMetadata) != sourceDigest {
		return "", errors.New("original Release metadata changed during preparation; no Bundle was published")
	}
	digest, err := release.BuildAirgapBundleWithDigest(options.Release, offline, output)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(options.Stdout, "[OK] Airgap Bundle verified: %s\n", output)
	fmt.Fprintf(options.Stdout, "[OK] Bundle SHA-256: %s\n", digest)
	return output, nil
}

func preparationLogs(root string) (string, error) {
	if root == "" {
		root = DefaultLogRoot
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("Airgap log root must be a private, non-symlink directory")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Geteuid() {
		return "", errors.New("Airgap log root must be owned by the current user")
	}
	return os.MkdirTemp(root, "prepare-")
}

func preparationEnvironment(work, cache, infra, solution string, rt managedruntime.Resolved, options Options, vllm string) map[string]string {
	oras, _ := rt.ToolPath("oras")
	env := map[string]string{
		"PATH": strings.Join(append(rt.ToolDirectories(), "/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"), string(os.PathListSeparator)),
		"HOME": filepath.Join(work, "home"), "TMPDIR": filepath.Join(work, "tmp"), "LC_ALL": "C", "DEBIAN_FRONTEND": "noninteractive",
		"DOCKER_CONFIG": filepath.Join(work, "docker-auth"), "AWS_CONFIG_FILE": "/dev/null", "AWS_SHARED_CREDENTIALS_FILE": "/dev/null", "AWS_EC2_METADATA_DISABLED": "true",
		"AWS_ACCESS_KEY_ID": options.AWSCredential.AccessKeyID, "AWS_SECRET_ACCESS_KEY": options.AWSCredential.SecretAccessKey,
		"AWS_DEFAULT_REGION": options.AWSCredential.Region, "AWS_REGION": options.AWSCredential.Region,
		"EVA_INFRA_VERSION_FILE": infra, "EVA_SOLUTION_VERSION_FILE": solution, "EVA_CACHE_ROOT": cache,
		"EVA_SITE_ID": "airgap-preparation", "HARBOR_ASSET_DIR": filepath.Join(cache, "harbor"), "HARBOR_INSTALL_ROOT": filepath.Join(work, "harbor"),
		"COMPONENTS": "all", "PULL_PLATFORM": "linux/amd64", "STRICT_MISSING": "true", "DRIVER_REPO_MODE": "full", "NVIDIA_DRIVER_PACKAGE": options.DriverPackage,
		"NVIDIA_TARGET_KERNEL":     options.TargetKernel,
		"EVA_MANAGED_IMAGE_EXPORT": "true", "K3S_PAUSE_IMAGE": "rancher/mirrored-pause:3.6",
		"EVA_ORAS_BINARY":                  oras,
		"EVA_AGENT_QDRANT_SNAPSHOT_SOURCE": "harbor", "EVA_AGENT_QDRANT_VALUES_FILE": "values-k3s.harbor.yaml", "EVA_AGENT_VLLM_VALUES_FILE": vllm,
	}
	// The Python backend and Go validator must use the same exact selection.
	if value, set := os.LookupEnv("EVA_VISION_MODELS"); set {
		env["EVA_VISION_MODELS"] = value
	}
	// Explicit target compatibility inputs must reach the CUDA download backend.
	// Do not inherit general host APT configuration or cache/work overrides.
	for _, key := range []string{"EVA_CUDA_TARGET_STATUS", "EVA_CUDA_UBUNTU_SOURCES", "EVA_CUDA_GCC_MAJOR"} {
		if value := os.Getenv(key); value != "" {
			env[key] = value
		}
	}
	// Proxy and public CA settings are transport configuration, not version or
	// component overrides. User AWS/Docker/Python configuration is not inherited.
	for _, key := range []string{"http_proxy", "https_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR", "AWS_CA_BUNDLE"} {
		if value := os.Getenv(key); value != "" {
			env[key] = value
		}
	}
	return env
}

func runProcess(ctx context.Context, options remote.ProcessOptions) error {
	command := exec.CommandContext(ctx, options.Path, options.Args...)
	command.Dir, command.Stdin, command.Stdout, command.Stderr = options.Dir, options.Streams.Stdin, options.Streams.Stdout, options.Streams.Stderr
	command.Env = []string{}
	for key, value := range options.Env {
		command.Env = append(command.Env, key+"="+value)
	}
	return command.Run()
}

func ensureRuntime(root string) (managedruntime.Resolved, error) {
	return ensureRuntimeWithBootstrap(root, managedruntime.BootstrapOnline)
}

func ensureRuntimeWithBootstrap(root string, bootstrap func(string) (managedruntime.Resolved, error)) (managedruntime.Resolved, error) {
	if root == "" {
		root = managedruntime.DefaultRoot
	}
	if resolved, err := managedruntime.Resolve(root); err == nil {
		return resolved, nil
	}
	if info, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		// The Tool installer creates an empty Runtime placeholder. As in Local
		// preparation, remove only a real, empty directory before bootstrap.
		// Remove refuses a directory populated concurrently; never remove a tree.
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return managedruntime.Resolved{}, errors.New("existing managed Runtime is invalid; repair it before Airgap preparation; inspect it with sudo eva runtime validate")
		}
		if err := os.Remove(root); err != nil {
			return managedruntime.Resolved{}, fmt.Errorf("existing managed Runtime is invalid or not empty; repair it before Airgap preparation; inspect it with sudo eva runtime validate: %w", err)
		}
	}
	return bootstrap(root)
}

func preflight(ctx context.Context) error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" || os.Geteuid() != 0 {
		return errors.New("Airgap preparation requires sudo on Ubuntu 24.04 linux/amd64")
	}
	osRelease, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return err
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(osRelease), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			fields[key] = strings.Trim(value, "\"")
		}
	}
	if fields["ID"] != "ubuntu" || fields["VERSION_ID"] != "24.04" {
		return errors.New("Airgap preparation supports Ubuntu 24.04 only; match the target package repositories and kernel")
	}
	for _, name := range []string{"bash", "curl", "docker", "aws", "sudo", "apt-get", "apt-cache", "apt", "dpkg", "dpkg-scanpackages", "gpg", "tar", "gzip", "unzip", "sha256sum", "find", "awk", "sed", "sort", "python3"} {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("Airgap preparation prerequisite missing: %s", name)
		}
	}
	command := exec.CommandContext(ctx, "docker", "info", "--format", "{{.OSType}}/{{.Architecture}}")
	output, err := command.Output()
	if value := strings.TrimSpace(string(output)); err != nil || value != "linux/x86_64" && value != "linux/amd64" {
		return errors.New("a working linux/amd64 Docker daemon is required for image transport")
	}
	return nil
}

func vllmValuesFile(catalog, profile string) (string, error) {
	// PRO6000 without MIG uses the published single whole-GPU Values.
	if profile == "PRO6000x1" {
		profile = "L40sx1"
	}
	contents, err := os.ReadFile(catalog)
	if err != nil {
		return "", err
	}
	var values map[string]string
	if err := yaml.Unmarshal(contents, &values); err != nil {
		return "", errors.New("invalid Release solution version catalog")
	}
	version := values["eva_agent_release"]
	if version == "" {
		version = values["eva_agent_deploy_version"]
	}
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if len(parts) < 3 {
		return "", errors.New("Release catalog must pin eva_agent_release")
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return "", errors.New("invalid pinned Agent version")
	}
	if major > 3 || major == 3 && minor >= 2 {
		return "values-k3s." + profile + ".docker.yaml", nil
	}
	return "values-k3s." + profile + ".yaml", nil
}

func validateAssets(cache string) error {
	return validateAssetsWith(cache, remote.ValidateVisionModels)
}

// validateLocalAssets checks a Local cache extracted on the target. Every file
// was hashed while it was extracted from the digest-checked eva-offline, so
// Vision model weights are matched to their manifest by layout and size only.
func validateLocalAssets(cache string) error {
	return validateAssetsWith(cache, remote.ValidateVisionModelsLayout)
}

func validateAssetsWith(cache string, validateVision func(string) error) error {
	for _, validate := range []func(string) error{remote.ValidateOfflineAssets, remote.ValidateModels, remote.ValidateQdrantSnapshots, validateVision} {
		if err := validate(cache); err != nil {
			return err
		}
	}
	for _, prefix := range []string{"", "infra-"} {
		if err := remote.ValidateImageLists(cache, prefix+"images-all.txt", prefix+"images-pulled.txt", prefix+"images-missing.txt"); err != nil {
			return fmt.Errorf("%simages: %w", prefix, err)
		}
	}
	for _, pattern := range []string{"python-debs/*.deb", "harbor/harbor-offline-installer-*.tgz", "nvidia/nvidia-driver-repo.tar.gz", "nvidia/nvidia-driver-repo.manifest.txt", "cuda/cuda-toolkit-12-8-repo.tar.gz", "cuda/cuda-toolkit-12-8-repo.tar.gz.sha256", "cuda/cuda-toolkit-12-8-repo.manifest.txt", "eva-iam/*.tgz", "eva-agent/eva-agent-init-*.tgz", "eva-agent/eva-agent-vllm-*.tgz", "qdrant/*.tgz", "k3s/k3s-airgap-images-amd64.tar.zst"} {
		matches, err := filepath.Glob(filepath.Join(cache, pattern))
		if err != nil || len(matches) == 0 {
			return fmt.Errorf("required offline asset is missing: %s", pattern)
		}
		for _, match := range matches {
			if err := requireNonempty(match); err != nil {
				return err
			}
		}
	}
	return nil
}

func requireNonempty(name string) error {
	file, err := openArchiveSource(name, nil)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return fmt.Errorf("required asset is empty: %s", filepath.Base(name))
	}
	return nil
}

func transportImageList(cache string) ([]string, error) {
	seen := map[string]bool{}
	for _, name := range []string{"images-pulled.txt", "infra-images-pulled.txt", "n8n-images.txt"} {
		file := filepath.Join(cache, "images", name)
		if err := requireNonempty(file); err != nil {
			return nil, err
		}
		contents, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(contents), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if !imagePattern.MatchString(line) {
				return nil, errors.New("invalid image reference in transport list")
			}
			seen[line] = true
		}
	}
	images := make([]string, 0, len(seen))
	for image := range seen {
		images = append(images, image)
	}
	sort.Strings(images)
	return images, nil
}

func validateDriverManifest(cache string, options Options) error {
	contents, err := os.ReadFile(filepath.Join(cache, "nvidia/nvidia-driver-repo.manifest.txt"))
	if err != nil {
		return err
	}
	lines := "\n" + string(contents) + "\n"
	for _, expected := range []string{"Driver package: " + options.DriverPackage, "Target kernel: " + options.TargetKernel} {
		if !strings.Contains(lines, "\n"+expected+"\n") {
			return errors.New("driver repository does not match the selected package/target kernel; rebuild before publishing Bundle")
		}
	}
	return nil
}

func validateRepositoryChecksum(path string) error {
	contents, err := os.ReadFile(path + ".sha256")
	if err != nil {
		return fmt.Errorf("read GPU repository checksum: %w", err)
	}
	fields := strings.Fields(string(contents))
	if len(fields) != 2 || fields[1] != filepath.Base(path) || len(fields[0]) != 64 {
		return fmt.Errorf("invalid GPU repository checksum: %s", filepath.Base(path))
	}
	file, err := openArchiveSource(path, nil)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != fields[0] {
		return fmt.Errorf("GPU repository checksum mismatch: %s; rebuild before publishing Bundle", filepath.Base(path))
	}
	return nil
}

func writePreparationReport(cache string, options Options, infra, solution string) error {
	report := map[string]string{"schema_version": "v1", "release": options.Release.Metadata.Version, "platform": "ubuntu24.04/amd64", "vllm_profile": options.VLLMProfile, "driver_package": options.DriverPackage, "target_kernel": options.TargetKernel, "qdrant_snapshot_source": "harbor"}
	for key, file := range map[string]string{"infra_catalog_sha256": infra, "solution_catalog_sha256": solution, "source_release_sha256": options.Release.MetadataPath} {
		contents, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(contents)
		report[key] = hex.EncodeToString(digest[:])
	}
	contents, err := yaml.Marshal(report)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cache, "airgap-preparation.yaml"), contents, 0o600)
}

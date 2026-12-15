package utils

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/shini4i/argo-compare/cmd/argo-compare/utils/logger"
	"github.com/shini4i/argo-compare/internal/helpers"
	"github.com/shini4i/argo-compare/internal/ports"
	"github.com/shini4i/argo-compare/internal/ui"
)

// ErrFailedToDownloadChart indicates Helm failed to pull the requested chart.
var ErrFailedToDownloadChart = errors.New("failed to download chart")

// ErrInvalidValueFile is returned when a helm.valueFiles entry is rejected for
// security reasons (empty, absolute path, or parent-directory traversal).
var ErrInvalidValueFile = errors.New("invalid valueFile path")

// ErrInvalidChartCachePath is returned when a source's repoURL or chart carries a "." or ".."
// path segment, which would move its cache directory out of the cache or into another slot.
var ErrInvalidChartCachePath = errors.New("invalid chart cache path")

// ociScheme is the optional scheme prefix ArgoCD accepts on an OCI repoURL.
const ociScheme = "oci://"

// ErrUnsafeChartArchive is returned when a chart archive holds a link, a special file, or a
// path outside the extract directory.
var ErrUnsafeChartArchive = errors.New("unsafe chart archive")

// chartCacheDir is the directory a chart's tarball is cached in: cacheDir/repoURL/dir(chart),
// keeping an OCI namespace as a directory so same-named charts on one host do not collide.
// repoURL and chartName come from the Application, and cleaning a dot segment away would let
// one repository write into the slot another repository reads from.
func chartCacheDir(cacheDir, repoURL, chartName string) (string, error) {
	repoURL = strings.TrimPrefix(repoURL, ociScheme)
	for _, segment := range strings.Split(repoURL+"/"+chartName, "/") {
		if segment == "." || segment == ".." {
			return "", fmt.Errorf("%w: repoURL %q with chart %q has a %q path segment",
				ErrInvalidChartCachePath, repoURL, chartName, segment)
		}
	}
	return filepath.Join(filepath.Clean(cacheDir), repoURL, path.Dir(chartName)), nil
}

// validateValueFile requires a values file to sit inside the run's temporary
// directory, which holds both the materialized charts and the files pulled from
// multi-source ref sources. The caller resolves each Application-supplied path
// against one of those roots; this is the last gate before helm's argv.
func validateValueFile(vf, tmpDir string) error {
	if vf == "" {
		return fmt.Errorf("%w: path must not be empty", ErrInvalidValueFile)
	}
	if !filepath.IsAbs(vf) {
		return fmt.Errorf("%w: path must be resolved before rendering: %q", ErrInvalidValueFile, vf)
	}
	// Strictly inside: the render directory itself is not a values file, and an
	// unset tmpDir cleans to "." so every absolute path fails closed.
	root := filepath.Clean(tmpDir)
	if !strings.HasPrefix(filepath.Clean(vf), root+string(filepath.Separator)) {
		return fmt.Errorf("%w: %q is not inside the render directory %q", ErrInvalidValueFile, vf, root)
	}
	return nil
}

// ErrInvalidReleaseName is returned when a release name breaks helm's naming rule.
var ErrInvalidReleaseName = errors.New("invalid release name")

// releaseNameRe and maxReleaseNameLen are helm's own release-name rule.
var releaseNameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

const maxReleaseNameLen = 53

// validateReleaseName applies helm's release-name rule before the name reaches argv. Helm
// checks it too, but only after parsing flags, so a name like "--post-renderer=x" would be
// taken as a flag first.
func validateReleaseName(name string) error {
	if len(name) > maxReleaseNameLen || !releaseNameRe.MatchString(name) {
		return fmt.Errorf("%w: %q must match %s and be at most %d characters",
			ErrInvalidReleaseName, name, releaseNameRe, maxReleaseNameLen)
	}
	return nil
}

// helmParamNameRe is the allowlist for helm parameter names forwarded to
// --set / --set-string. Dots and brackets have legitimate meaning
// (path separators and array indices in Helm's strvals grammar). Characters
// outside this set — particularly '=', ',', '{', '}', and '\' — either
// corrupt the key=value format or inject new assignments when the argv element
// is re-parsed by helm's strvals library.
var helmParamNameRe = regexp.MustCompile(`^[A-Za-z0-9_.[\]-]+$`)

// validateHelmParamName rejects a parameter name that contains strvals
// metacharacters which would silently overwrite unrelated chart values.
// Dots and brackets are intentional and therefore allowed.
func validateHelmParamName(name string) error {
	if !helmParamNameRe.MatchString(name) {
		return fmt.Errorf("helm parameter name contains characters invalid for --set: %q", name)
	}
	return nil
}

// escapeHelmSetValue escapes special characters in a helm `--set` /
// `--set-string` value so helm's strvals parser treats them literally:
//   - '\' is an escape character in strvals; escape it first
//   - ',' separates assignments; escape to keep the value atomic
//   - '{...}' is interpreted as a list literal; escape braces
//
// The parameter name is validated separately by validateHelmParamName; dots in
// names are intentional path separators and must not be escaped.
func escapeHelmSetValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, ",", `\,`)
	v = strings.ReplaceAll(v, "{", `\{`)
	v = strings.ReplaceAll(v, "}", `\}`)
	return v
}

// registryLoginHost returns the host portion of an OCI repo URL, which may
// carry a repository namespace. `helm registry login` rejects a repository
// path with "invalid reference", and credentials are resolved by host at
// pull time, so a host-scoped login still covers a namespaced pull ref.
func registryLoginHost(repoURL string) string {
	host, _, _ := strings.Cut(repoURL, "/")
	return host
}

// isOCIRegistry returns true if the repo URL refers to an OCI registry (no http/https scheme).
func isOCIRegistry(repoURL string) bool {
	return repoURL != "" &&
		!strings.HasPrefix(repoURL, "http://") &&
		!strings.HasPrefix(repoURL, "https://")
}

// RealHelmChartProcessor coordinates Helm CLI interactions for chart lifecycle tasks.
type RealHelmChartProcessor struct {
	Log *logger.Logger
}

// GenerateValuesFile writes a source's inline Helm values to path, taking them
// from values when set and otherwise marshalling valuesObject. Its parent
// directory is created; supplying neither form is an error.
func (g RealHelmChartProcessor) GenerateValuesFile(path, values string, valuesObject map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), workDirPerm); err != nil {
		return fmt.Errorf("failed to create values directory for %q: %w", path, err)
	}

	yamlFile, err := os.Create(path) // #nosec G304 -- path is composed by the renderer from the run's temporary directory
	if err != nil {
		return fmt.Errorf("create values file %q: %w", path, err)
	}

	defer func(yamlFile *os.File) {
		if err := yamlFile.Close(); err != nil {
			g.Log.Errorf("failed to close values file %s: %v", yamlFile.Name(), err)
		}
	}(yamlFile)

	var data []byte
	if values != "" {
		// Write the 'values' field if it is provided
		data = []byte(values)
	} else if valuesObject != nil {
		// Serialize the 'valuesObject' if it is provided
		data, err = yaml.Marshal(valuesObject)
		if err != nil {
			return fmt.Errorf("marshal valuesObject for %q: %w", path, err)
		}
	} else {
		return errors.New("either 'values' or 'valuesObject' must be provided")
	}

	if _, err := yamlFile.Write(data); err != nil {
		return fmt.Errorf("write values file %q: %w", path, err)
	}

	return nil
}

// DownloadHelmChart fetches a specified version of a Helm chart from a given repository URL and
// stores it in a cache directory. The function leverages the provided CmdRunner to execute
// the helm pull command and Globber to deal with possible non-standard chart naming.
// If the chart is already present in the cache, the function just logs the information and doesn't download it again.
// The context can be used to cancel the download or set a timeout.
func (g RealHelmChartProcessor) DownloadHelmChart(ctx context.Context, deps ports.HelmDeps, req ports.ChartDownloadRequest) error {
	// Normalize OCI URLs: ArgoCD manifests may specify repoURL with an "oci://" scheme prefix.
	// Strip it so that cache paths, credential matching, and helm commands receive a bare hostname.
	req.RepoURL = strings.TrimPrefix(req.RepoURL, ociScheme)

	chartLocation, err := chartCacheDir(req.CacheDir, req.RepoURL, req.ChartName)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(chartLocation, workDirPerm); err != nil {
		return fmt.Errorf("failed to create chart cache directory %q: %w", chartLocation, err)
	}

	// A bit hacky, but we need to support cases when helm chart tgz filename does not follow the standard naming convention
	// For example, sonarqube-4.0.0+315.tgz
	// Only the last component names the file: helm pull --destination writes a flat <name>-<version>.tgz
	chartFileName, err := deps.Globber.Glob(fmt.Sprintf("%s/%s-%s*.tgz", chartLocation, filepath.Base(req.ChartName), req.TargetRevision))
	if err != nil {
		return fmt.Errorf("failed to search for chart %s version %s in %s: %w", req.ChartName, req.TargetRevision, chartLocation, err)
	}

	if len(chartFileName) == 0 {
		if err := g.downloadChartFromRepo(ctx, deps, req, chartLocation); err != nil {
			return err
		}
	} else {
		g.Log.Debugf("Version [%s] of [%s] chart is present in the cache...",
			ui.Cyan(req.TargetRevision),
			ui.Cyan(req.ChartName))
	}

	return nil
}

// downloadChartFromRepo performs the actual helm pull operation with retry logic.
// It resolves credentials via the provider chain and delegates to OCI or HTTP-specific pull methods.
func (g RealHelmChartProcessor) downloadChartFromRepo(ctx context.Context, deps ports.HelmDeps, req ports.ChartDownloadRequest, chartLocation string) error {
	creds := resolveCredentials(ctx, g.Log, deps.CredentialProviders, req.RepoURL)

	g.Log.Debugf("Downloading version [%s] of [%s] chart...",
		ui.Cyan(req.TargetRevision),
		ui.Cyan(req.ChartName))

	if isOCIRegistry(req.RepoURL) {
		// A repoURL carrying a namespace is still one registry to log into, and
		// REPO_CREDS_* entries are matched exactly, so a credential naming the
		// bare host has to be tried before the pull goes out unauthenticated.
		if host := registryLoginHost(req.RepoURL); creds.Username == "" && host != req.RepoURL {
			creds = resolveCredentials(ctx, g.Log, deps.CredentialProviders, host)
		}
		return g.pullOCIChart(ctx, deps.CmdRunner, req, creds, chartLocation)
	}

	return g.pullHTTPChart(ctx, deps.CmdRunner, req, creds, chartLocation)
}

// resolveCredentials iterates the provider chain and returns the first matching credentials.
// Returns empty credentials if no provider matches. Provider errors are logged and cause
// fallthrough to the next provider in the chain.
func resolveCredentials(ctx context.Context, log *logger.Logger, providers []ports.CredentialProvider, registryURL string) ports.RegistryCredentials {
	for _, p := range providers {
		if p.Matches(registryURL) {
			creds, err := p.GetCredentials(ctx, registryURL)
			if err != nil {
				log.Warningf("Credential provider failed for [%s]: %v; trying next provider", registryURL, err)
				continue
			}
			if creds.Username != "" && creds.Password != "" {
				return creds
			}
		}
	}
	return ports.RegistryCredentials{}
}

// pullOCIChart downloads a chart from an OCI registry.
// If credentials are available, it first runs "helm registry login" before
// pulling. The password is piped to helm via stdin (--password-stdin) so it
// never appears in argv, where it would be readable by any local user through
// /proc/<pid>/cmdline.
func (g RealHelmChartProcessor) pullOCIChart(ctx context.Context, cmdRunner ports.CmdRunner, req ports.ChartDownloadRequest, creds ports.RegistryCredentials, chartLocation string) error {
	// Authenticate with the OCI registry if credentials are available.
	if creds.Username != "" && creds.Password != "" {
		loginHost := registryLoginHost(req.RepoURL)

		g.Log.Debugf("Logging into OCI registry [%s]...", ui.Cyan(loginHost))

		stdout, stderr, err := cmdRunner.RunWithStdin(ctx, creds.Password, "helm",
			"registry", "login",
			loginHost,
			"--username", creds.Username,
			"--password-stdin")

		g.logOutput(stdout, stderr)

		if err != nil {
			return fmt.Errorf("failed to login to OCI registry %q: %w", loginHost, err)
		}
	}

	// Pull the chart from OCI registry (no --repo, --username, --password flags).
	pullRef := fmt.Sprintf("oci://%s/%s", req.RepoURL, req.ChartName)

	err := helpers.WithRetry(ctx, g.downloadRetryConfig(req), func() error {
		stdout, stderr, runErr := cmdRunner.Run(ctx, "helm",
			"pull", pullRef,
			flagDestination, chartLocation,
			flagVersion, req.TargetRevision)
		if runErr != nil {
			return helmFailure(runErr, stderr)
		}

		g.logOutput(stdout, stderr)
		return nil
	})

	if err != nil {
		return fmt.Errorf("%w: %w", ErrFailedToDownloadChart, err)
	}

	return nil
}

// pullRepoName is the repository entry name used in the temporary
// repositories.yaml generated for authenticated HTTP chart pulls.
const pullRepoName = "argo-compare-repo"

// workDirPerm is the mode of every directory this file creates under the
// chart cache and the run's temporary directory.
const workDirPerm = 0o750

// chartFilePerm is the mode for files extracted from a chart archive.
const chartFilePerm = 0o640

// Helm CLI flag names shared by multiple helm invocations in this file.
const (
	flagDestination      = "--destination"
	flagVersion          = "--version"
	flagRepositoryConfig = "--repository-config"
	flagRepositoryCache  = "--repository-cache"
)

// pullHTTPChart downloads a chart from an HTTP/HTTPS Helm repository.
//
// Without credentials the chart is pulled directly via --repo. With
// credentials, `helm pull` offers no --password-stdin equivalent and passing
// --password in argv would expose the secret to any local user through
// /proc/<pid>/cmdline. Instead, credentials are written to a temporary
// repositories.yaml and the chart is pulled through that named repo entry
// (helm resolves repo-entry credentials only for name-based pulls, not for
// --repo URLs). `helm repo update` is required first because name-based pulls
// read the repo index from the local cache.
//
// The generated repositories.yaml lives in the OS temp directory with
// owner-only (0600) permissions and is removed by the deferred cleanup.
func (g RealHelmChartProcessor) pullHTTPChart(ctx context.Context, cmdRunner ports.CmdRunner, req ports.ChartDownloadRequest, creds ports.RegistryCredentials, chartLocation string) error {
	hasCreds := creds.Username != "" && creds.Password != ""

	var repoCfgPath, repoCachePath string
	if hasCreds {
		entry := helmRepoEntry{
			Name:     pullRepoName,
			URL:      req.RepoURL,
			Username: creds.Username,
			Password: creds.Password,
		}
		var cleanup func()
		var err error
		repoCfgPath, repoCachePath, cleanup, err = writeRepoEntriesConfig("", []helmRepoEntry{entry})
		if err != nil {
			return err
		}
		defer cleanup()
	}

	err := helpers.WithRetry(ctx, g.downloadRetryConfig(req), func() error {
		if hasCreds {
			return g.pullThroughRepoConfig(ctx, cmdRunner, req, chartLocation, repoCfgPath, repoCachePath)
		}

		stdout, stderr, runErr := cmdRunner.Run(ctx, "helm",
			"pull",
			"--repo", req.RepoURL,
			req.ChartName,
			flagVersion, req.TargetRevision,
			flagDestination, chartLocation,
		)
		if runErr != nil {
			return helmFailure(runErr, stderr)
		}

		g.logOutput(stdout, stderr)
		return nil
	})

	if err != nil {
		return fmt.Errorf("%w: %w", ErrFailedToDownloadChart, err)
	}

	return nil
}

// pullThroughRepoConfig refreshes the index cache for the temporary repo entry
// and pulls the requested chart through it. Both helm invocations reference the
// isolated repository config and cache so the host helm configuration is never
// touched and credentials stay inside the generated repositories.yaml.
func (g RealHelmChartProcessor) pullThroughRepoConfig(ctx context.Context, cmdRunner ports.CmdRunner, req ports.ChartDownloadRequest, chartLocation, repoCfgPath, repoCachePath string) error {
	stdout, stderr, err := cmdRunner.Run(ctx, "helm",
		"repo", "update", pullRepoName,
		flagRepositoryConfig, repoCfgPath,
		flagRepositoryCache, repoCachePath,
	)
	if err != nil {
		return fmt.Errorf("update repo index for %q: %w", req.RepoURL, helmFailure(err, stderr))
	}
	g.logOutput(stdout, stderr)

	stdout, stderr, err = cmdRunner.Run(ctx, "helm",
		"pull", fmt.Sprintf("%s/%s", pullRepoName, req.ChartName),
		flagVersion, req.TargetRevision,
		flagDestination, chartLocation,
		flagRepositoryConfig, repoCfgPath,
		flagRepositoryCache, repoCachePath,
	)
	if err != nil {
		return helmFailure(err, stderr)
	}
	g.logOutput(stdout, stderr)
	return nil
}

// downloadRetryConfig returns the default retry policy for pulling req's chart. Each failed
// attempt that will be retried is logged as a warning, so a failure that a later attempt
// recovers from does not read as fatal.
func (g RealHelmChartProcessor) downloadRetryConfig(req ports.ChartDownloadRequest) helpers.RetryConfig {
	cfg := helpers.DefaultRetryConfig()
	maxAttempts := cfg.MaxAttempts
	cfg.OnRetry = func(attempt int, err error, delay time.Duration) {
		g.Log.Warningf("Downloading version [%s] of [%s] chart: attempt %d/%d failed, retrying in %s: %v",
			ui.Cyan(req.TargetRevision), ui.Cyan(req.ChartName), attempt, maxAttempts, delay, err)
	}
	return cfg
}

// helmFailure returns err with helm's stderr appended, so the error states why helm failed.
// The stderr lines are joined with "; " and helm's "Error:" prefix is dropped from each, so
// the message stays on one log line. err is returned unchanged when stderr is blank.
func helmFailure(err error, stderr string) error {
	var parts []string
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "Error:"))
		if line != "" {
			parts = append(parts, line)
		}
	}
	if len(parts) == 0 {
		return err
	}
	return fmt.Errorf("%w: %s", err, strings.Join(parts, "; "))
}

// logOutput logs stdout and stderr from command execution if non-empty.
func (g RealHelmChartProcessor) logOutput(stdout, stderr string) {
	if len(stdout) > 0 {
		g.Log.Info(stdout)
	}
	if len(stderr) > 0 {
		g.Log.Error(stderr)
	}
}

// chartMetadata is the slice of Chart.yaml we need to detect subchart
// dependencies. Helm charts can declare many more fields; we deliberately
// ignore them.
type chartMetadata struct {
	Dependencies []chartDependency `yaml:"dependencies"`
}

// chartDependency mirrors the on-disk shape of a Chart.yaml dependency entry.
type chartDependency struct {
	Name       string `yaml:"name"`
	Version    string `yaml:"version"`
	Repository string `yaml:"repository"`
}

// helmRepoFile mirrors helm's repositories.yaml schema as written by
// `helm repo add`. We generate one per-render so each subchart-bearing chart
// gets an isolated repo config and the host environment is left untouched.
type helmRepoFile struct {
	APIVersion   string          `yaml:"apiVersion"`
	Repositories []helmRepoEntry `yaml:"repositories"`
}

// helmRepoEntry represents a single repository entry in helm's repositories.yaml.
type helmRepoEntry struct {
	Name     string `yaml:"name"`
	URL      string `yaml:"url"`
	Username string `yaml:"username,omitempty"`
	Password string `yaml:"password,omitempty"`
}

// noopCleanup is the cleanup func returned by writeRepoConfig on its early
// error paths. Those paths fail before any temp file or directory is created
// (or after cleaning up inline), so the caller's deferred cleanup must be safe
// to call yet has nothing to remove.
func noopCleanup() {
	// Intentionally empty: no resources were acquired on this path.
}

// BuildChartDependencies runs `helm dependency build` against chartDir so that
// subcharts listed in Chart.yaml are fetched into chartDir/charts/. It is a
// no-op when the chart has no Chart.yaml or no dependencies.
//
// Credentials for each unique HTTP(S) dependency repository URL are resolved
// via the credential provider chain and written into a temporary
// repositories.yaml passed to helm via --repository-config. The repository
// cache is also redirected to a temp dir so concurrent runs and the host's
// helm config never interfere.
//
// scratchDir bounds the lifetime of the generated credentials file and helm
// repo cache to the caller's cleanup boundary (typically the per-run tmpDir
// under cfg.TempDirBase). This keeps credentials inside the directory the
// orchestrator will RemoveAll, instead of leaking under /tmp on hard
// termination outside our deferred cleanup.
//
// OCI subchart dependencies (`repository: oci://...`) are not yet supported:
// helm's OCI auth uses a separate registry config, and the few private OCI
// helm registries we ship against today are referenced as top-level
// `spec.source.chart` entries rather than as subcharts. Charts with OCI deps
// will surface helm's own error message verbatim — easier to diagnose than a
// silent skip.
func (g RealHelmChartProcessor) BuildChartDependencies(ctx context.Context, deps ports.HelmDeps, chartDir, scratchDir string) error {
	meta, err := readChartMetadata(chartDir)
	if err != nil {
		return err
	}
	if meta == nil || len(meta.Dependencies) == 0 {
		return nil
	}

	repoCfgPath, repoCachePath, cleanup, err := g.writeRepoConfig(ctx, deps, meta.Dependencies, scratchDir)
	if err != nil {
		return err
	}
	defer cleanup()

	g.Log.Debugf("Building subchart dependencies for chart at [%s]", ui.Cyan(chartDir))

	stdout, stderr, err := deps.CmdRunner.Run(ctx, "helm",
		"dependency", "build",
		flagRepositoryConfig, repoCfgPath,
		flagRepositoryCache, repoCachePath,
		chartDir,
	)
	g.logOutput(stdout, stderr)
	if err != nil {
		return fmt.Errorf("helm dependency build for %q: %w", chartDir, err)
	}
	return nil
}

// readChartMetadata reads chartDir/Chart.yaml and returns its parsed metadata.
// A missing Chart.yaml is not an error — non-Helm path sources legitimately
// have none, and BuildChartDependencies must remain a no-op for them.
func readChartMetadata(chartDir string) (*chartMetadata, error) {
	raw, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml")) // #nosec G304 -- chartDir is owned by argo-compare under TmpDir
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read Chart.yaml in %q: %w", chartDir, err)
	}
	var meta chartMetadata
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("parse Chart.yaml in %q: %w", chartDir, err)
	}
	return &meta, nil
}

// writeRepoConfig writes a fresh repositories.yaml describing each unique
// HTTP(S) dependency repository in deps, with credentials supplied from the
// provider chain when available. It returns the config file path, a separate
// repository-cache directory, and a cleanup func that removes both. The
// caller MUST invoke cleanup once helm dependency build returns.
//
// scratchDir bounds both files to the run's cleanup boundary so that on hard
// termination (panic / SIGKILL) the credentials file does not leak into the
// system /tmp outside the orchestrator's deferred RemoveAll.
func (g RealHelmChartProcessor) writeRepoConfig(ctx context.Context, helmDeps ports.HelmDeps, deps []chartDependency, scratchDir string) (string, string, func(), error) {
	seen := make(map[string]struct{})
	var entries []helmRepoEntry
	entryCount := 0
	for _, dep := range deps {
		if dep.Repository == "" || strings.HasPrefix(dep.Repository, "file://") {
			continue
		}
		if strings.HasPrefix(dep.Repository, ociScheme) {
			// helm handles OCI auth via registry config, not repositories.yaml.
			// Skip silently so helm surfaces its own error if creds are needed.
			continue
		}
		if strings.HasPrefix(dep.Repository, "@") {
			// Alias-prefixed repos refer to entries the user has previously
			// registered with `helm repo add`. We run with an isolated repo
			// config so the alias is not resolvable here; let helm surface
			// its own clearer error rather than silently writing a bogus
			// `url: "@alias"` entry into our config.
			g.Log.Debugf("Skipping alias-based dependency %q; argo-compare uses an isolated repo config", dep.Repository)
			continue
		}
		if _, ok := seen[dep.Repository]; ok {
			continue
		}
		seen[dep.Repository] = struct{}{}

		creds := resolveCredentials(ctx, g.Log, helmDeps.CredentialProviders, dep.Repository)
		entries = append(entries, helmRepoEntry{
			Name:     fmt.Sprintf("argo-compare-dep-%d", entryCount),
			URL:      dep.Repository,
			Username: creds.Username,
			Password: creds.Password,
		})
		entryCount++
	}

	return writeRepoEntriesConfig(scratchDir, entries)
}

// writeRepoEntriesConfig writes the given repository entries to a fresh
// repositories.yaml under scratchDir (the OS default temp directory when
// empty) and creates a matching repository-cache directory. The file is
// created by os.CreateTemp with owner-only (0600) permissions, which is the
// access control for the credentials it may contain. It returns the config
// file path, the cache directory path, and a cleanup func that removes both.
// The caller MUST invoke cleanup once the helm invocation that consumes the
// config returns.
func writeRepoEntriesConfig(scratchDir string, entries []helmRepoEntry) (string, string, func(), error) {
	repoCfgFile, err := os.CreateTemp(scratchDir, "argo-compare-helm-repos-*.yaml")
	if err != nil {
		return "", "", noopCleanup, fmt.Errorf("create repositories.yaml tempfile: %w", err)
	}
	repoCfgPath := repoCfgFile.Name()

	cleanup := func() {
		_ = os.Remove(repoCfgPath)
	}

	encoded, err := yaml.Marshal(helmRepoFile{APIVersion: "v1", Repositories: entries})
	if err != nil {
		_ = repoCfgFile.Close()
		cleanup()
		return "", "", noopCleanup, fmt.Errorf("marshal repositories.yaml: %w", err)
	}
	if _, err := repoCfgFile.Write(encoded); err != nil {
		_ = repoCfgFile.Close()
		cleanup()
		return "", "", noopCleanup, fmt.Errorf("write repositories.yaml: %w", err)
	}
	if err := repoCfgFile.Close(); err != nil {
		cleanup()
		return "", "", noopCleanup, fmt.Errorf("close repositories.yaml: %w", err)
	}

	repoCachePath, err := os.MkdirTemp(scratchDir, "argo-compare-helm-cache-")
	if err != nil {
		cleanup()
		return "", "", noopCleanup, fmt.Errorf("create repository cache tempdir: %w", err)
	}

	combinedCleanup := func() {
		cleanup()
		_ = os.RemoveAll(repoCachePath)
	}
	return repoCfgPath, repoCachePath, combinedCleanup, nil
}

// ExtractHelmChart unpacks the cached tarball for req into req.ExtractDir. It fails when no
// tarball or more than one matches, and with ErrUnsafeChartArchive when the archive holds
// anything but regular files and directories inside ExtractDir.
func (g RealHelmChartProcessor) ExtractHelmChart(ctx context.Context, deps ports.HelmDeps, req ports.ChartExtractRequest) error {
	g.Log.Debugf("Extracting [%s] chart version [%s] to %s...",
		ui.Cyan(req.ChartName),
		ui.Cyan(req.ChartVersion),
		req.ExtractDir)

	chartLocation, err := chartCacheDir(req.CacheDir, req.RepoURL, req.ChartName)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(req.ExtractDir, workDirPerm); err != nil {
		return fmt.Errorf("failed to create chart extraction directory %q: %w", req.ExtractDir, err)
	}

	searchPattern := fmt.Sprintf("%s/%s-%s*.tgz",
		chartLocation,
		filepath.Base(req.ChartName),
		req.ChartVersion)

	chartFileName, err := deps.Globber.Glob(searchPattern)
	if err != nil {
		return err
	}

	if len(chartFileName) == 0 {
		return errors.New("chart file not found")
	}

	if len(chartFileName) > 1 {
		return errors.New("more than one chart file found, please check your cache directory")
	}

	return extractChartArchive(ctx, chartFileName[0], req.ExtractDir)
}

// extractChartArchive unpacks the gzipped tarball at archivePath into destDir. The archive can
// come from any registry the change under review names, and helm follows symlinks when loading
// a chart, so links, special files and paths leaving destDir fail with ErrUnsafeChartArchive.
func extractChartArchive(ctx context.Context, archivePath, destDir string) error {
	archive, err := os.Open(archivePath) // #nosec G304 -- archivePath comes from the chart cache glob
	if err != nil {
		return fmt.Errorf("open chart archive %q: %w", archivePath, err)
	}
	defer func() { _ = archive.Close() }()

	gz, err := gzip.NewReader(archive)
	if err != nil {
		return fmt.Errorf("read chart archive %q: %w", archivePath, err)
	}
	defer func() { _ = gz.Close() }()

	root, err := os.OpenRoot(destDir)
	if err != nil {
		return fmt.Errorf("open chart extraction directory %q: %w", destDir, err)
	}
	defer func() { _ = root.Close() }()

	tr := tar.NewReader(contextReader{ctx: ctx, r: gz})
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read chart archive %q: %w", archivePath, err)
		}
		if err := extractChartEntry(tr, hdr, archivePath, root); err != nil {
			return err
		}
	}
}

// contextReader fails every Read once ctx is done, so cancelling stops extraction mid-file.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

// Read reads from the wrapped reader unless the context is already done.
func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// extractChartEntry writes one tar entry through root, refusing anything extractChartArchive
// documents as unsafe. root confines every write to the extract directory.
func extractChartEntry(tr *tar.Reader, hdr *tar.Header, archivePath string, root *os.Root) error {
	if hdr.Typeflag == tar.TypeXGlobalHeader {
		return nil
	}
	if !filepath.IsLocal(hdr.Name) {
		return fmt.Errorf("%w: %q holds %q, which leaves the extract directory",
			ErrUnsafeChartArchive, archivePath, hdr.Name)
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		return root.MkdirAll(hdr.Name, workDirPerm)
	case tar.TypeReg:
		if err := root.MkdirAll(filepath.Dir(hdr.Name), workDirPerm); err != nil {
			return err
		}
		out, err := root.OpenFile(hdr.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, chartFilePerm)
		if err != nil {
			return fmt.Errorf("extract %q from %q: %w", hdr.Name, archivePath, err)
		}
		_, copyErr := io.Copy(out, tr) // #nosec G110 -- an oversized archive only exhausts the run that asked for it
		closeErr := out.Close()
		return errors.Join(copyErr, closeErr)
	default:
		return fmt.Errorf("%w: %q holds %q of unsupported type %q; only regular files and directories are allowed",
			ErrUnsafeChartArchive, archivePath, hdr.Name, string(hdr.Typeflag))
	}
}

// RenderAppSource uses the Helm CLI to render the templates of a given chart.
// It takes a cmdRunner to run the Helm command and a request containing the chart
// information needed for rendering.
//
// Argument ordering mirrors ArgoCD's helm renderer: the chart's own values.yaml
// is auto-loaded by `helm template`, then explicit valueFiles from the
// Application's spec.source.helm.valueFiles are applied in order, then any
// inline values from spec.source.helm.values / valuesObject, and finally
// spec.source.helm.parameters as `--set` / `--set-string`. Helm always applies
// `--set` on top of `--values`, which matches ArgoCD's documented precedence
// (parameters > valuesObject > values > valueFiles). The inline values file is
// only added when it exists on disk so that Applications without inline values
// do not crash on a missing path.
//
// The context can be used to cancel the rendering or set a timeout.
func (g RealHelmChartProcessor) RenderAppSource(ctx context.Context, cmdRunner ports.CmdRunner, req ports.ChartRenderRequest) error {
	g.Log.Debugf("Rendering [%s] chart's version [%s] templates for [%s] using release name [%s]",
		ui.Cyan(req.ChartName),
		ui.Cyan(req.ChartVersion),
		ui.Cyan(req.TargetType),
		ui.Cyan(req.ReleaseName))

	if err := validateReleaseName(req.ReleaseName); err != nil {
		return err
	}

	// --release-name is a boolean (nest output under the release name); ReleaseName is the
	// NAME positional that follows it.
	args := []string{
		"template",
		"--release-name", req.ReleaseName,
		req.ChartDir,
		"--output-dir", req.OutputDir,
	}

	for _, vf := range req.ValueFiles {
		if err := validateValueFile(vf, req.TmpDir); err != nil {
			return err
		}
		args = append(args, "--values", vf)
	}

	if _, err := os.Stat(req.InlineValuesFile); err == nil || !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return fmt.Errorf("check inline values file %q: %w", req.InlineValuesFile, err)
		}
		args = append(args, "--values", req.InlineValuesFile)
	}

	for _, p := range req.Parameters {
		if err := validateHelmParamName(p.Name); err != nil {
			return err
		}
		flag := "--set"
		if p.ForceString {
			flag = "--set-string"
		}
		args = append(args, flag, fmt.Sprintf("%s=%s", p.Name, escapeHelmSetValue(p.Value)))
	}

	args = append(args, "--namespace", req.Namespace)

	_, stderr, err := cmdRunner.Run(ctx, "helm", args...)

	if len(stderr) > 0 {
		// Helm may emit warnings via stderr even on success; log them for visibility.
		g.Log.Error(stderr)
	}

	return err
}

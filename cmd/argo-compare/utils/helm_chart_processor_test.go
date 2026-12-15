package utils

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shini4i/argo-compare/cmd/argo-compare/utils/logger"

	"github.com/shini4i/argo-compare/cmd/argo-compare/mocks"
	"github.com/shini4i/argo-compare/internal/models"
	"github.com/shini4i/argo-compare/internal/ports"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestGenerateValuesFile(t *testing.T) {
	helmChartProcessor := RealHelmChartProcessor{}

	tmpDir := t.TempDir()

	values := "fullnameOverride: ingress-nginx\ncontroller:\n  kind: DaemonSet\n  service:\n    externalTrafficPolicy: Local\n    annotations:\n      fancyAnnotation: false\n"

	// Test case 1: the parent directory is created on the way
	valuesPath := filepath.Join(tmpDir, "values", "src", "a3f91c2e", "ingress-nginx-values.yaml")
	err := helmChartProcessor.GenerateValuesFile(valuesPath, values, nil)
	assert.NoError(t, err, "expected no error, got %v", err)

	// Read the generated file
	generatedValues, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, values, string(generatedValues))

	// Test case 2: Error when the parent directory cannot be created
	blocker := filepath.Join(tmpDir, "blocker")
	assert.NoError(t, os.WriteFile(blocker, nil, 0o600))
	err = helmChartProcessor.GenerateValuesFile(filepath.Join(blocker, "values.yaml"), values, nil)
	assert.Error(t, err, "expected error, got nil")
	assert.Contains(t, err.Error(), "failed to create values directory")

	// Test case 3: Error when the parent exists but the file itself cannot be created
	taken := filepath.Join(tmpDir, "taken")
	assert.NoError(t, os.MkdirAll(taken, 0o750))
	err = helmChartProcessor.GenerateValuesFile(taken, values, nil)
	assert.Error(t, err, "a directory occupying the values path must surface an error")
	assert.NotContains(t, err.Error(), "failed to create values directory",
		"case 3 must fail in os.Create, not MkdirAll")

	// Test case 4: valuesObject is marshalled when values is empty
	objectPath := filepath.Join(tmpDir, "object-values.yaml")
	require.NoError(t, helmChartProcessor.GenerateValuesFile(objectPath, "", map[string]any{"replicaCount": 2}))
	marshalled, err := os.ReadFile(objectPath)
	require.NoError(t, err)
	assert.Contains(t, string(marshalled), "replicaCount: 2")

	// Test case 5: Error when neither values nor valuesObject is provided
	err = helmChartProcessor.GenerateValuesFile(filepath.Join(tmpDir, "empty-values.yaml"), "", nil)
	assert.Error(t, err, "expected error when both values and valuesObject are empty")
	assert.Contains(t, err.Error(), "either 'values' or 'valuesObject' must be provided")
}

func TestDownloadHelmChart(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	// Create the mocks
	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	// Test case 1: chart exists in cache
	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{filepath.Join(cacheDir, "ingress-nginx-3.34.0.tgz")}, nil)
	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "https://chart.example.com",
		ChartName:      "ingress-nginx",
		TargetRevision: "3.34.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.NoError(t, err, "expected no error, got %v", err)
}

func TestDownloadHelmChart_HTTPWithCredentials(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

	staticProvider := NewStaticCredentialProvider([]models.RepoCredentials{
		{Url: "https://chart.example.com", Username: "user", Password: "pass"},
	})
	deps := ports.HelmDeps{
		CmdRunner:           mockCmdRunner,
		Globber:             mockGlobber,
		CredentialProviders: []ports.CredentialProvider{staticProvider},
	}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)

	// Credentials must never appear in argv (visible via /proc/<pid>/cmdline);
	// they are written to a temporary repositories.yaml instead, and the chart
	// is pulled through the named repo entry.
	updateCall := mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"repo", "update", pullRepoName,
		"--repository-config", gomock.Any(),
		"--repository-cache", gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, args ...string) (string, string, error) {
			cfg, err := os.ReadFile(args[4])
			assert.NoError(t, err)
			assert.Contains(t, string(cfg), "username: user")
			assert.Contains(t, string(cfg), "password: pass")
			assert.Contains(t, string(cfg), "url: https://chart.example.com")
			return "", "", nil
		})
	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull", pullRepoName+"/ingress-nginx",
		"--version", "3.34.0",
		"--destination", gomock.Any(),
		"--repository-config", gomock.Any(),
		"--repository-cache", gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, args ...string) (string, string, error) {
			for _, a := range args {
				assert.NotContains(t, a, "pass", "credentials must not leak into helm pull argv")
			}
			return "", "", nil
		}).After(updateCall)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "https://chart.example.com",
		ChartName:      "ingress-nginx",
		TargetRevision: "3.34.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.NoError(t, err)
}

func TestDownloadHelmChart_HTTPWithoutCredentials(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)
	// No --username, --password flags when credentials are empty.
	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull",
		"--repo", "https://public-charts.example.com",
		"my-chart",
		"--version", "1.0.0",
		"--destination", gomock.Any()).Return("", "", nil)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "https://public-charts.example.com",
		ChartName:      "my-chart",
		TargetRevision: "1.0.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.NoError(t, err)
}

func TestDownloadHelmChart_HTTPRepoUpdateFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

	staticProvider := NewStaticCredentialProvider([]models.RepoCredentials{
		{Url: "https://chart.example.com", Username: "user", Password: "pass"},
	})
	deps := ports.HelmDeps{
		CmdRunner:           mockCmdRunner,
		Globber:             mockGlobber,
		CredentialProviders: []ports.CredentialProvider{staticProvider},
	}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)
	// helm repo update fails on every retry attempt; helm pull must never run
	// (no expectation is registered for it, so an invocation would fail the test).
	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"repo", "update", pullRepoName,
		"--repository-config", gomock.Any(),
		"--repository-cache", gomock.Any()).
		Return("", "Error: index fetch failed: 401\n", errors.New("exit status 1")).Times(3)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "https://chart.example.com",
		ChartName:      "ingress-nginx",
		TargetRevision: "3.34.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.ErrorIs(t, err, ErrFailedToDownloadChart)
	assert.Contains(t, err.Error(), "update repo index for")
	assert.Contains(t, err.Error(), "index fetch failed: 401", "helm's stderr must reach the final error")
}

func TestWriteRepoEntriesConfig(t *testing.T) {
	entry := helmRepoEntry{
		Name:     "test-repo",
		URL:      "https://chart.example.com",
		Username: "user",
		Password: "pass",
	}

	cfgPath, cachePath, cleanup, err := writeRepoEntriesConfig("", []helmRepoEntry{entry})
	assert.NoError(t, err)

	// The config file's owner-only permissions are the access control for the
	// credentials it carries; anything broader is a regression.
	info, err := os.Stat(cfgPath)
	assert.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	content, err := os.ReadFile(cfgPath)
	assert.NoError(t, err)
	assert.Contains(t, string(content), "apiVersion: v1")
	assert.Contains(t, string(content), "name: test-repo")
	assert.Contains(t, string(content), "url: https://chart.example.com")
	assert.Contains(t, string(content), "username: user")
	assert.Contains(t, string(content), "password: pass")

	cacheInfo, err := os.Stat(cachePath)
	assert.NoError(t, err)
	assert.True(t, cacheInfo.IsDir())

	cleanup()
	_, err = os.Stat(cfgPath)
	assert.True(t, os.IsNotExist(err), "cleanup must remove the credentials file")
	_, err = os.Stat(cachePath)
	assert.True(t, os.IsNotExist(err), "cleanup must remove the cache directory")
}

func TestDownloadHelmChart_HTTPFailedDownload(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	osErr := &exec.ExitError{ProcessState: &os.ProcessState{}}
	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)
	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull",
		"--repo", "https://chart.example.com",
		"ingress-nginx",
		"--version", "3.34.0",
		"--destination", gomock.Any()).Return("", "dummy error message", osErr).Times(3)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "https://chart.example.com",
		ChartName:      "ingress-nginx",
		TargetRevision: "3.34.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.ErrorIsf(t, err, ErrFailedToDownloadChart, "expected error %v, got %v", ErrFailedToDownloadChart, err)
	assert.Contains(t, err.Error(), "dummy error message", "the final error must carry helm's own message")
}

func TestHelmFailure(t *testing.T) {
	base := errors.New("exit status 1")

	assert.Same(t, base, helmFailure(base, " \n"), "empty stderr must leave the error unchanged")
	assert.Same(t, base, helmFailure(base, "Error:\n"), "a bare Error: prefix carries no reason")

	err := helmFailure(base, "WARNING: config is group-readable\nError: repo cannot be reached: unexpected EOF\n")
	require.ErrorIs(t, err, base)
	assert.Equal(t,
		"exit status 1: WARNING: config is group-readable; repo cannot be reached: unexpected EOF",
		err.Error(), "every stderr line must be kept on one line without helm's Error: prefix")
}

func TestDownloadHelmChart_HTTPTransientFailureIsReportedAsRetry(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	var logBuf strings.Builder
	logger.RedirectForTest(t, &logBuf)

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)
	pull := func() *gomock.Call {
		return mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"pull",
			"--repo", "https://chart.example.com",
			"ingress-nginx",
			"--version", "3.34.0",
			"--destination", gomock.Any())
	}
	gomock.InOrder(
		pull().Return("", "Error: looks like \"https://chart.example.com\" is not a valid chart repository or cannot be reached: unexpected EOF\n",
			&exec.ExitError{ProcessState: &os.ProcessState{}}),
		pull().Return("", "", nil),
	)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "https://chart.example.com",
		ChartName:      "ingress-nginx",
		TargetRevision: "3.34.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	require.NoError(t, err)

	out := logBuf.String()
	assert.Contains(t, out, "attempt 1/3")
	assert.Contains(t, out, "retrying in 1s")
	assert.Contains(t, out, "unexpected EOF", "the reason for the retry must stay visible")
	for _, line := range strings.Split(out, "\n") {
		assert.False(t, strings.HasPrefix(line, "Error:"),
			"a recovered failure must not be printed as a bare helm error: %q", line)
	}
}

func TestDownloadHelmChart_OCIWithCredentials(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

	staticProvider := NewStaticCredentialProvider([]models.RepoCredentials{
		{Url: "123456789012.dkr.ecr.us-east-1.amazonaws.com", Username: "AWS", Password: "ecr-token"},
	})
	deps := ports.HelmDeps{
		CmdRunner:           mockCmdRunner,
		Globber:             mockGlobber,
		CredentialProviders: []ports.CredentialProvider{staticProvider},
	}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)

	// Expect helm registry login first, with the password piped via stdin so it
	// never appears in argv (visible via /proc/<pid>/cmdline).
	mockCmdRunner.EXPECT().RunWithStdin(gomock.Any(), "ecr-token", "helm",
		"registry", "login",
		"123456789012.dkr.ecr.us-east-1.amazonaws.com",
		"--username", "AWS",
		"--password-stdin").Return("", "", nil)

	// Then expect helm pull without --repo, --username, --password.
	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull", "oci://123456789012.dkr.ecr.us-east-1.amazonaws.com/my-chart",
		"--destination", gomock.Any(),
		"--version", "1.0.0").Return("", "", nil)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		ChartName:      "my-chart",
		TargetRevision: "1.0.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.NoError(t, err)
}

func TestDownloadHelmChart_OCIWithoutCredentials(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)

	// No helm registry login. Just helm pull.
	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull", "oci://ghcr.io/my-org/my-chart",
		"--destination", gomock.Any(),
		"--version", "2.0.0").Return("", "", nil)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "ghcr.io/my-org",
		ChartName:      "my-chart",
		TargetRevision: "2.0.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.NoError(t, err)
}

func TestDownloadHelmChart_OCITransientFailureIsReportedAsRetry(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	var logBuf strings.Builder
	logger.RedirectForTest(t, &logBuf)

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)
	pull := func() *gomock.Call {
		return mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"pull", "oci://ghcr.io/my-org/my-chart",
			"--destination", gomock.Any(),
			"--version", "2.0.0")
	}
	gomock.InOrder(
		pull().Return("", "Error: failed to fetch manifest: unexpected EOF\n",
			&exec.ExitError{ProcessState: &os.ProcessState{}}),
		pull().Return("", "", nil),
	)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "ghcr.io/my-org",
		ChartName:      "my-chart",
		TargetRevision: "2.0.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	require.NoError(t, err)

	out := logBuf.String()
	assert.Contains(t, out, "attempt 1/3")
	assert.Contains(t, out, "unexpected EOF")
	for _, line := range strings.Split(out, "\n") {
		assert.False(t, strings.HasPrefix(line, "Error:"),
			"a recovered failure must not be printed as a bare helm error: %q", line)
	}
}

func TestDownloadHelmChart_OCIPrefixNormalization(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)

	// Even though RepoURL has "oci://" prefix, the pull ref should not double it
	// and helm registry login should receive a bare hostname.
	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull", "oci://ghcr.io/my-org/my-chart",
		"--destination", gomock.Any(),
		"--version", "2.0.0").Return("", "", nil)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "oci://ghcr.io/my-org",
		ChartName:      "my-chart",
		TargetRevision: "2.0.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.NoError(t, err)
}

// tarEntry describes one member of a chart archive built by writeChartArchive.
type tarEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
}

// writeChartArchive writes a gzipped tarball holding entries to archivePath.
func writeChartArchive(t *testing.T, archivePath string, entries []tarEntry) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(archivePath), 0o755))
	f, err := os.Create(archivePath)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if e.typeflag == tar.TypeXGlobalHeader {
			// archive/tar accepts only PAXRecords on a global header.
			require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: e.typeflag, PAXRecords: map[string]string{"comment": "x"}}))
			continue
		}
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Linkname: e.linkname, Mode: 0o644}
		if e.typeflag == tar.TypeDir {
			hdr.Mode = 0o755
		}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if e.typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
}

func TestExtractHelmChart(t *testing.T) {
	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	baseDir := t.TempDir()
	cacheDir := filepath.Join(baseDir, "cache")
	repoURL := "oci://registry.example.com/charts"
	chartLocation := filepath.Join(cacheDir, "registry.example.com", "charts")
	pattern := fmt.Sprintf("%s/%s-%s*.tgz", chartLocation, "ingress-nginx", "3.34.0")
	archive := filepath.Join(chartLocation, "ingress-nginx-3.34.0.tgz")
	writeChartArchive(t, archive, []tarEntry{
		{name: "ingress-nginx/", typeflag: tar.TypeDir},
		{name: "ingress-nginx/Chart.yaml", typeflag: tar.TypeReg, body: "name: ingress-nginx\n"},
		{name: "ingress-nginx/templates/cm.yaml", typeflag: tar.TypeReg, body: "kind: ConfigMap\n"},
	})

	newRequest := func(extractDir string) ports.ChartExtractRequest {
		return ports.ChartExtractRequest{
			CacheDir:     cacheDir,
			RepoURL:      repoURL,
			ChartName:    "ingress-nginx",
			ChartVersion: "3.34.0",
			ExtractDir:   extractDir,
		}
	}

	t.Run("extracts the single matching archive", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockGlobber := mocks.NewMockGlobber(ctrl)
		mockGlobber.EXPECT().Glob(pattern).Return([]string{archive}, nil)
		extractDir := filepath.Join(t.TempDir(), "charts", "target", "a3f91c2e")

		err := helmChartProcessor.ExtractHelmChart(context.Background(), ports.HelmDeps{Globber: mockGlobber}, newRequest(extractDir))
		require.NoError(t, err)
		content, err := os.ReadFile(filepath.Join(extractDir, "ingress-nginx", "templates", "cm.yaml"))
		require.NoError(t, err)
		assert.Equal(t, "kind: ConfigMap\n", string(content))
	})

	t.Run("skips a pax global header", func(t *testing.T) {
		withHeader := filepath.Join(t.TempDir(), "ingress-nginx-3.34.0.tgz")
		writeChartArchive(t, withHeader, []tarEntry{
			{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader},
			{name: "ingress-nginx/Chart.yaml", typeflag: tar.TypeReg, body: "name: ingress-nginx\n"},
		})
		ctrl := gomock.NewController(t)
		mockGlobber := mocks.NewMockGlobber(ctrl)
		mockGlobber.EXPECT().Glob(pattern).Return([]string{withHeader}, nil)
		extractDir := t.TempDir()

		err := helmChartProcessor.ExtractHelmChart(context.Background(), ports.HelmDeps{Globber: mockGlobber}, newRequest(extractDir))
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(extractDir, "ingress-nginx", "Chart.yaml"))
	})

	t.Run("more than one matching archive", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockGlobber := mocks.NewMockGlobber(ctrl)
		mockGlobber.EXPECT().Glob(pattern).Return([]string{archive, archive + ".2"}, nil)

		err := helmChartProcessor.ExtractHelmChart(context.Background(), ports.HelmDeps{Globber: mockGlobber}, newRequest(t.TempDir()))
		assert.Error(t, err)
	})

	t.Run("glob failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockGlobber := mocks.NewMockGlobber(ctrl)
		mockGlobber.EXPECT().Glob(pattern).Return(nil, os.ErrPermission)

		err := helmChartProcessor.ExtractHelmChart(context.Background(), ports.HelmDeps{Globber: mockGlobber}, newRequest(t.TempDir()))
		assert.ErrorIs(t, err, os.ErrPermission)
	})

	t.Run("no matching archive", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockGlobber := mocks.NewMockGlobber(ctrl)
		mockGlobber.EXPECT().Glob(pattern).Return(nil, nil)

		err := helmChartProcessor.ExtractHelmChart(context.Background(), ports.HelmDeps{Globber: mockGlobber}, newRequest(t.TempDir()))
		assert.Error(t, err)
	})

	t.Run("corrupt archive", func(t *testing.T) {
		corrupt := filepath.Join(t.TempDir(), "ingress-nginx-3.34.0.tgz")
		require.NoError(t, os.WriteFile(corrupt, []byte("not a tarball"), 0o644))
		ctrl := gomock.NewController(t)
		mockGlobber := mocks.NewMockGlobber(ctrl)
		mockGlobber.EXPECT().Glob(pattern).Return([]string{corrupt}, nil)

		err := helmChartProcessor.ExtractHelmChart(context.Background(), ports.HelmDeps{Globber: mockGlobber}, newRequest(t.TempDir()))
		assert.Error(t, err)
	})

	t.Run("cache path escape is refused before globbing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		req := newRequest(t.TempDir())
		req.RepoURL = "https://evil.example/../../registry.example.com"

		err := helmChartProcessor.ExtractHelmChart(context.Background(), ports.HelmDeps{Globber: mocks.NewMockGlobber(ctrl)}, req)
		assert.ErrorIs(t, err, ErrInvalidChartCachePath)
	})
}

func TestContextReader_StopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := contextReader{ctx: ctx, r: strings.NewReader("chart content")}

	buf := make([]byte, 5)
	n, err := r.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, 5, n)

	cancel()
	_, err = r.Read(buf)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestExtractHelmChart_RejectsUnsafeEntries pins that a chart archive from a registry the change
// under review chose cannot plant links or write outside the extract directory: helm follows
// symlinks when it loads a chart, so a link would render runner files into the diff.
func TestExtractHelmChart_RejectsUnsafeEntries(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.yaml")
	require.NoError(t, os.WriteFile(outside, []byte("token: hunter2\n"), 0o644))

	tests := []struct {
		name  string
		entry tarEntry
	}{
		{name: "symlink to a runner file", entry: tarEntry{name: "demo/templates/leak.yaml", typeflag: tar.TypeSymlink, linkname: outside}},
		{name: "relative symlink", entry: tarEntry{name: "demo/templates/leak.yaml", typeflag: tar.TypeSymlink, linkname: "../../../secret.yaml"}},
		{name: "hardlink", entry: tarEntry{name: "demo/templates/leak.yaml", typeflag: tar.TypeLink, linkname: outside}},
		{name: "parent traversal", entry: tarEntry{name: "../escape.yaml", typeflag: tar.TypeReg, body: "x"}},
		{name: "absolute path", entry: tarEntry{name: "/tmp/escape.yaml", typeflag: tar.TypeReg, body: "x"}},
		{name: "fifo", entry: tarEntry{name: "demo/templates/pipe.yaml", typeflag: tar.TypeFifo}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cacheDir := t.TempDir()
			archive := filepath.Join(cacheDir, "registry.example.com", "demo-1.0.0.tgz")
			writeChartArchive(t, archive, []tarEntry{
				{name: "demo/Chart.yaml", typeflag: tar.TypeReg, body: "name: demo\n"},
				tt.entry,
			})
			ctrl := gomock.NewController(t)
			mockGlobber := mocks.NewMockGlobber(ctrl)
			mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{archive}, nil)
			extractDir := filepath.Join(t.TempDir(), "extract")

			err := RealHelmChartProcessor{Log: logger.New("test")}.ExtractHelmChart(context.Background(),
				ports.HelmDeps{Globber: mockGlobber},
				ports.ChartExtractRequest{CacheDir: cacheDir, RepoURL: "registry.example.com", ChartName: "demo", ChartVersion: "1.0.0", ExtractDir: extractDir})
			require.ErrorIs(t, err, ErrUnsafeChartArchive)

			_, statErr := os.Lstat(filepath.Join(extractDir, "demo", "templates", "leak.yaml"))
			assert.True(t, os.IsNotExist(statErr), "unsafe entry must not be written")
			_, statErr = os.Lstat(filepath.Join(filepath.Dir(extractDir), "escape.yaml"))
			assert.True(t, os.IsNotExist(statErr), "nothing may be written outside the extract directory")
		})
	}
}

func TestRenderAppSource(t *testing.T) {
	t.Run("inline values file present, no valueFiles", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		inlinePath := filepath.Join(tmpDir, "my-chart-values-src.yaml")
		assert.NoError(t, os.WriteFile(inlinePath, []byte("key: value"), 0o644))

		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			ChartVersion:     "1.2.3",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
		}

		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--values", inlinePath,
			"--namespace", "my-namespace").Return("", "", nil)

		assert.NoError(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})

	t.Run("no inline values, no valueFiles - relies on chart's auto-loaded values.yaml", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			ChartVersion:     "1.2.3",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
		}

		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--namespace", "my-namespace").Return("", "", nil)

		assert.NoError(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})

	t.Run("valueFiles applied in order before inline values", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		inlinePath := filepath.Join(tmpDir, "my-chart-values-src.yaml")
		assert.NoError(t, os.WriteFile(inlinePath, []byte("override: true"), 0o644))

		chartDir := fmt.Sprintf("%s/charts/src/my-chart", tmpDir)
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			ChartVersion:     "1.2.3",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
			ValueFiles: []string{
				fmt.Sprintf("%s/values.yaml", chartDir),
				fmt.Sprintf("%s/environment.yaml", chartDir),
				fmt.Sprintf("%s/worker.yaml", chartDir),
			},
		}

		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			chartDir,
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--values", fmt.Sprintf("%s/values.yaml", chartDir),
			"--values", fmt.Sprintf("%s/environment.yaml", chartDir),
			"--values", fmt.Sprintf("%s/worker.yaml", chartDir),
			"--values", inlinePath,
			"--namespace", "my-namespace").Return("", "", nil)

		assert.NoError(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})

	t.Run("valueFiles without inline values", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		chartDir := fmt.Sprintf("%s/charts/src/my-chart", tmpDir)
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			ChartVersion:     "1.2.3",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
			ValueFiles:       []string{fmt.Sprintf("%s/production.yaml", chartDir)},
		}

		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			chartDir,
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--values", fmt.Sprintf("%s/production.yaml", chartDir),
			"--namespace", "my-namespace").Return("", "", nil)

		assert.NoError(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})

	// A "$ref/path" entry resolves outside the chart directory, so the renderer
	// must accept any path inside TmpDir, not only chart-relative ones.
	t.Run("valueFiles from a ref source outside the chart dir", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		chartDir := fmt.Sprintf("%s/charts/src/my-chart", tmpDir)
		refFile := fmt.Sprintf("%s/refs/src/values/envs/prod/values.yaml", tmpDir)
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
			ValueFiles:       []string{refFile},
		}

		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			chartDir,
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--values", refFile,
			"--namespace", "my-namespace").Return("", "", nil)

		assert.NoError(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})

	t.Run("parameters render as --set / --set-string after values", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			ChartVersion:     "1.2.3",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
			Parameters: []models.HelmParameter{
				{Name: "image.repository", Value: "registry.example.com/app", ForceString: false},
				{Name: "image.tag", Value: "2.0.0", ForceString: true},
			},
		}

		chartDir := fmt.Sprintf("%s/charts/src/my-chart", tmpDir)
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			chartDir,
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--set", "image.repository=registry.example.com/app",
			"--set-string", "image.tag=2.0.0",
			"--namespace", "my-namespace").Return("", "", nil)

		assert.NoError(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})

	t.Run("commas in parameter values are escaped", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			ChartVersion:     "1.2.3",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
			Parameters: []models.HelmParameter{
				{Name: "nodeSelector", Value: "a=b,c=d"},
			},
		}

		chartDir := fmt.Sprintf("%s/charts/src/my-chart", tmpDir)
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			chartDir,
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--set", `nodeSelector=a=b\,c=d`,
			"--namespace", "my-namespace").Return("", "", nil)

		assert.NoError(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})

	t.Run("backslash and braces in values are escaped", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			ChartVersion:     "1.2.3",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
			Parameters: []models.HelmParameter{
				{Name: "annotations.note", Value: `a\b{x,y}`},
			},
		}

		chartDir := fmt.Sprintf("%s/charts/src/my-chart", tmpDir)
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			chartDir,
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--set", `annotations.note=a\\b\{x\,y\}`,
			"--namespace", "my-namespace").Return("", "", nil)

		assert.NoError(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})

	t.Run("parameter name with injection characters is rejected", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		// No Run() call expected — error must surface before helm is invoked.
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		for _, badName := range []string{"a=b", "x,y", "k{v}", `a\b`} {
			req := ports.ChartRenderRequest{
				ReleaseName:      "my-release",
				ChartName:        "my-chart",
				TmpDir:           tmpDir,
				TargetType:       "src",
				ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
				OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
				InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
				Namespace:        "ns",
				Parameters:       []models.HelmParameter{{Name: badName, Value: "v"}},
			}
			err := helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req)
			assert.Error(t, err, "name %q must be rejected", badName)
		}
	})

	t.Run("failed render surfaces error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

		tmpDir := t.TempDir()
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			ChartVersion:     "1.2.3",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
		}

		osErr := &exec.ExitError{ProcessState: &os.ProcessState{}}
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"template",
			"--release-name", "my-release",
			fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			"--output-dir", fmt.Sprintf("%s/templates/src", tmpDir),
			"--namespace", "my-namespace").Return("", "", osErr)

		assert.Error(t, helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req))
	})
}

func TestValidateValueFile(t *testing.T) {
	tmpDir := "/tmp/argo-compare-run"

	t.Run("paths inside the render directory pass", func(t *testing.T) {
		assert.NoError(t, validateValueFile(tmpDir+"/charts/src/my-chart/values.yaml", tmpDir))
		assert.NoError(t, validateValueFile(tmpDir+"/refs/src/values/envs/prod.yaml", tmpDir))
	})

	t.Run("empty path is rejected", func(t *testing.T) {
		err := validateValueFile("", tmpDir)
		assert.ErrorIs(t, err, ErrInvalidValueFile)
	})

	t.Run("unresolved relative path is rejected", func(t *testing.T) {
		for _, p := range []string{"values.yaml", "config/override.yaml", "../escape.yaml"} {
			err := validateValueFile(p, tmpDir)
			assert.ErrorIs(t, err, ErrInvalidValueFile, "expected ErrInvalidValueFile for %q", p)
		}
	})

	t.Run("path outside the render directory is rejected", func(t *testing.T) {
		for _, p := range []string{"/etc/passwd", tmpDir + "/../../etc/passwd", tmpDir + "-sibling/values.yaml"} {
			err := validateValueFile(p, tmpDir)
			assert.ErrorIs(t, err, ErrInvalidValueFile, "expected ErrInvalidValueFile for %q", p)
		}
	})

	t.Run("the render directory itself is not a values file", func(t *testing.T) {
		err := validateValueFile(tmpDir, tmpDir)
		assert.ErrorIs(t, err, ErrInvalidValueFile)
	})

	t.Run("an unset render directory fails closed", func(t *testing.T) {
		err := validateValueFile("/anything/values.yaml", "")
		assert.ErrorIs(t, err, ErrInvalidValueFile)
	})
}

func TestRenderAppSource_ValueFileValidation(t *testing.T) {
	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

	tmpDir := t.TempDir()

	for _, vf := range []string{"../escape.yaml", "/etc/passwd", ""} {
		req := ports.ChartRenderRequest{
			ReleaseName:      "my-release",
			ChartName:        "my-chart",
			TmpDir:           tmpDir,
			TargetType:       "src",
			ChartDir:         fmt.Sprintf("%s/charts/src/my-chart", tmpDir),
			OutputDir:        fmt.Sprintf("%s/templates/src", tmpDir),
			InlineValuesFile: filepath.Join(tmpDir, "my-chart-values-src.yaml"),
			Namespace:        "my-namespace",
			ValueFiles:       []string{vf},
		}
		err := helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req)
		assert.ErrorIs(t, err, ErrInvalidValueFile, "expected rejection of valueFile %q", vf)
	}
}

func TestRenderAppSource_ReleaseNameValidation(t *testing.T) {
	// The release name comes from the Application under review and sits in helm's argv, so a
	// name shaped like a flag would be parsed as one (e.g. --post-renderer runs a program).
	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl) // no Run() expected: helm must never start

	tmpDir := t.TempDir()
	invalid := []string{
		"--post-renderer=sh",
		"-n",
		"--namespace=injected",
		"Bad_Name",
		"",
		strings.Repeat("a", 54),
	}
	for _, name := range invalid {
		req := ports.ChartRenderRequest{
			ReleaseName: name,
			ChartName:   "my-chart",
			TmpDir:      tmpDir,
			TargetType:  "src",
			ChartDir:    filepath.Join(tmpDir, "charts", "src", "my-chart"),
			OutputDir:   filepath.Join(tmpDir, "templates", "src"),
		}
		err := helmChartProcessor.RenderAppSource(context.Background(), mockCmdRunner, req)
		assert.ErrorIs(t, err, ErrInvalidReleaseName, "expected rejection of release name %q", name)
	}
}

func TestValidateReleaseName_AcceptsHelmNames(t *testing.T) {
	for _, name := range []string{"my-release", "a", "my.release", "r1", strings.Repeat("a", 53)} {
		assert.NoError(t, validateReleaseName(name), "release name %q", name)
	}
}

func TestBuildChartDependencies(t *testing.T) {
	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}

	t.Run("no Chart.yaml is a no-op", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		// no Run() expected
		chartDir := t.TempDir()

		err := helmChartProcessor.BuildChartDependencies(context.Background(), ports.HelmDeps{CmdRunner: mockCmdRunner}, chartDir, t.TempDir())
		assert.NoError(t, err)
	})

	t.Run("Chart.yaml without dependencies is a no-op", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
		chartDir := t.TempDir()
		assert.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: my-chart\nversion: 1.0.0\n"), 0o644))

		err := helmChartProcessor.BuildChartDependencies(context.Background(), ports.HelmDeps{CmdRunner: mockCmdRunner}, chartDir, t.TempDir())
		assert.NoError(t, err)
	})

	t.Run("dependencies trigger helm dependency build with credentials", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

		staticProvider := NewStaticCredentialProvider([]models.RepoCredentials{
			{Url: "https://helm.example.com", Username: "ci", Password: "secret"},
		})
		deps := ports.HelmDeps{
			CmdRunner:           mockCmdRunner,
			CredentialProviders: []ports.CredentialProvider{staticProvider},
		}

		chartDir := t.TempDir()
		chartYaml := `apiVersion: v2
name: parent-chart
version: 0.1.0
dependencies:
  - name: child
    version: 1.2.3
    repository: https://helm.example.com
`
		assert.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte(chartYaml), 0o644))

		var capturedConfig string
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"dependency", "build",
			"--repository-config", gomock.Any(),
			"--repository-cache", gomock.Any(),
			chartDir,
		).DoAndReturn(func(_ context.Context, _ string, args ...string) (string, string, error) {
			// Read the repo config WHILE helm is "running" — cleanup runs afterwards.
			for i, a := range args {
				if a == "--repository-config" && i+1 < len(args) {
					b, readErr := os.ReadFile(args[i+1])
					if readErr != nil {
						return "", "", readErr
					}
					capturedConfig = string(b)
				}
			}
			return "", "", nil
		})

		err := helmChartProcessor.BuildChartDependencies(context.Background(), deps, chartDir, t.TempDir())
		assert.NoError(t, err)
		assert.Contains(t, capturedConfig, "https://helm.example.com")
		assert.Contains(t, capturedConfig, "username: ci")
		assert.Contains(t, capturedConfig, "password: secret")
	})

	t.Run("file:// and oci:// dependencies are skipped from repo config", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

		chartDir := t.TempDir()
		chartYaml := `apiVersion: v2
name: parent-chart
version: 0.1.0
dependencies:
  - name: local-dep
    version: 1.0.0
    repository: file://./charts/local
  - name: oci-dep
    version: 1.0.0
    repository: oci://my-registry.example/charts
`
		assert.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte(chartYaml), 0o644))

		var capturedConfig string
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"dependency", "build",
			"--repository-config", gomock.Any(),
			"--repository-cache", gomock.Any(),
			chartDir,
		).DoAndReturn(func(_ context.Context, _ string, args ...string) (string, string, error) {
			for i, a := range args {
				if a == "--repository-config" && i+1 < len(args) {
					b, readErr := os.ReadFile(args[i+1])
					if readErr != nil {
						return "", "", readErr
					}
					capturedConfig = string(b)
				}
			}
			return "", "", nil
		})

		err := helmChartProcessor.BuildChartDependencies(context.Background(), ports.HelmDeps{CmdRunner: mockCmdRunner}, chartDir, t.TempDir())
		assert.NoError(t, err)
		// Neither URL should appear: file:// and oci:// are skipped entirely.
		assert.NotContains(t, capturedConfig, "file://")
		assert.NotContains(t, capturedConfig, "oci://")
	})

	t.Run("temp files are written under scratchDir, not the system tmpdir", func(t *testing.T) {
		// Regression guard: credentials-bearing repositories.yaml and the helm
		// repo cache must live inside scratchDir so they share the caller's
		// cleanup boundary instead of leaking into /tmp on hard termination.
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

		chartDir := t.TempDir()
		scratchDir := t.TempDir()
		chartYaml := `apiVersion: v2
name: parent
version: 0.1.0
dependencies:
  - name: child
    version: 1.0.0
    repository: https://helm.example.com
`
		assert.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte(chartYaml), 0o644))

		var capturedRepoCfg, capturedRepoCache string
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"dependency", "build",
			"--repository-config", gomock.Any(),
			"--repository-cache", gomock.Any(),
			chartDir,
		).DoAndReturn(func(_ context.Context, _ string, args ...string) (string, string, error) {
			for i, a := range args {
				switch a {
				case "--repository-config":
					if i+1 < len(args) {
						capturedRepoCfg = args[i+1]
					}
				case "--repository-cache":
					if i+1 < len(args) {
						capturedRepoCache = args[i+1]
					}
				}
			}
			return "", "", nil
		})

		err := helmChartProcessor.BuildChartDependencies(context.Background(), ports.HelmDeps{CmdRunner: mockCmdRunner}, chartDir, scratchDir)
		assert.NoError(t, err)
		assert.True(t, strings.HasPrefix(capturedRepoCfg, scratchDir), "repositories.yaml must live under scratchDir (got %q, want prefix %q)", capturedRepoCfg, scratchDir)
		assert.True(t, strings.HasPrefix(capturedRepoCache, scratchDir), "repo cache must live under scratchDir (got %q, want prefix %q)", capturedRepoCache, scratchDir)
	})

	t.Run("alias-prefixed dependencies are skipped from repo config", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

		chartDir := t.TempDir()
		chartYaml := `apiVersion: v2
name: parent-chart
version: 0.1.0
dependencies:
  - name: aliased
    version: 1.0.0
    repository: "@my-helm-repo"
`
		assert.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte(chartYaml), 0o644))

		var capturedConfig string
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"dependency", "build",
			"--repository-config", gomock.Any(),
			"--repository-cache", gomock.Any(),
			chartDir,
		).DoAndReturn(func(_ context.Context, _ string, args ...string) (string, string, error) {
			for i, a := range args {
				if a == "--repository-config" && i+1 < len(args) {
					b, readErr := os.ReadFile(args[i+1])
					if readErr != nil {
						return "", "", readErr
					}
					capturedConfig = string(b)
				}
			}
			return "", "", nil
		})

		err := helmChartProcessor.BuildChartDependencies(context.Background(), ports.HelmDeps{CmdRunner: mockCmdRunner}, chartDir, t.TempDir())
		assert.NoError(t, err)
		assert.NotContains(t, capturedConfig, "@my-helm-repo", "alias deps must not be written to repositories.yaml")
	})

	t.Run("malformed Chart.yaml surfaces an error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

		chartDir := t.TempDir()
		assert.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("not: : : valid"), 0o644))

		err := helmChartProcessor.BuildChartDependencies(context.Background(), ports.HelmDeps{CmdRunner: mockCmdRunner}, chartDir, t.TempDir())
		assert.Error(t, err)
	})

	t.Run("helm CLI failure is wrapped", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

		chartDir := t.TempDir()
		chartYaml := `apiVersion: v2
name: parent
version: 0.1.0
dependencies:
  - name: child
    version: 1.0.0
    repository: https://helm.example.com
`
		assert.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte(chartYaml), 0o644))

		osErr := &exec.ExitError{ProcessState: &os.ProcessState{}}
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"dependency", "build",
			"--repository-config", gomock.Any(),
			"--repository-cache", gomock.Any(),
			chartDir,
		).Return("", "boom", osErr)

		err := helmChartProcessor.BuildChartDependencies(context.Background(), ports.HelmDeps{CmdRunner: mockCmdRunner}, chartDir, t.TempDir())
		assert.Error(t, err)
	})
}

func TestResolveCredentials(t *testing.T) {
	log := logger.New("test")

	t.Run("first matching provider wins", func(t *testing.T) {
		p1 := NewStaticCredentialProvider([]models.RepoCredentials{
			{Url: "https://charts.example.com", Username: "first", Password: "first-pass"},
		})
		p2 := NewStaticCredentialProvider([]models.RepoCredentials{
			{Url: "https://charts.example.com", Username: "second", Password: "second-pass"},
		})

		creds := resolveCredentials(context.Background(), log, []ports.CredentialProvider{p1, p2}, "https://charts.example.com")
		assert.Equal(t, "first", creds.Username)
		assert.Equal(t, "first-pass", creds.Password)
	})

	t.Run("no match returns empty", func(t *testing.T) {
		p := NewStaticCredentialProvider([]models.RepoCredentials{
			{Url: "https://other.com", Username: "user", Password: "pass"},
		})

		creds := resolveCredentials(context.Background(), log, []ports.CredentialProvider{p}, "https://charts.example.com")
		assert.Equal(t, ports.RegistryCredentials{}, creds)
	})

	t.Run("nil providers returns empty", func(t *testing.T) {
		creds := resolveCredentials(context.Background(), log, nil, "https://charts.example.com")
		assert.Equal(t, ports.RegistryCredentials{}, creds)
	})

	t.Run("partial credentials fall through to next provider", func(t *testing.T) {
		partialProvider := NewStaticCredentialProvider([]models.RepoCredentials{
			{Url: "https://charts.example.com", Username: "user-only", Password: ""},
		})
		completeProvider := NewStaticCredentialProvider([]models.RepoCredentials{
			{Url: "https://charts.example.com", Username: "full-user", Password: "full-pass"},
		})

		creds := resolveCredentials(context.Background(), log,
			[]ports.CredentialProvider{partialProvider, completeProvider},
			"https://charts.example.com")
		assert.Equal(t, "full-user", creds.Username)
		assert.Equal(t, "full-pass", creds.Password)
	})

	t.Run("provider error falls through to next", func(t *testing.T) {
		failing := &errorCredentialProvider{
			matchURL: "https://charts.example.com",
			err:      errors.New("token exchange failed"),
		}
		fallback := NewStaticCredentialProvider([]models.RepoCredentials{
			{Url: "https://charts.example.com", Username: "fallback", Password: "fallback-pass"},
		})

		creds := resolveCredentials(context.Background(), log, []ports.CredentialProvider{failing, fallback}, "https://charts.example.com")
		assert.Equal(t, "fallback", creds.Username)
	})
}

// errorCredentialProvider is a test helper that always returns an error from GetCredentials.
type errorCredentialProvider struct {
	matchURL string
	err      error
}

func (p *errorCredentialProvider) Matches(registryURL string) bool {
	return registryURL == p.matchURL
}

func (p *errorCredentialProvider) GetCredentials(_ context.Context, _ string) (ports.RegistryCredentials, error) {
	return ports.RegistryCredentials{}, p.err
}

func TestDownloadHelmChart_OCILoginFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

	staticProvider := NewStaticCredentialProvider([]models.RepoCredentials{
		{Url: "123456789012.dkr.ecr.us-east-1.amazonaws.com", Username: "AWS", Password: "ecr-token"},
	})
	deps := ports.HelmDeps{
		CmdRunner:           mockCmdRunner,
		Globber:             mockGlobber,
		CredentialProviders: []ports.CredentialProvider{staticProvider},
	}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)

	// helm registry login fails.
	mockCmdRunner.EXPECT().RunWithStdin(gomock.Any(), "ecr-token", "helm",
		"registry", "login",
		"123456789012.dkr.ecr.us-east-1.amazonaws.com",
		"--username", "AWS",
		"--password-stdin").Return("", "login failed", errors.New("login error"))

	// helm pull should NOT be called.

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		ChartName:      "my-chart",
		TargetRevision: "1.0.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to login to OCI registry")
}

func TestDownloadHelmChart_OCINamespacedChart(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	var globbed string
	mockGlobber.EXPECT().Glob(gomock.Any()).DoAndReturn(func(pattern string) ([]string, error) {
		globbed = pattern
		return []string{}, nil
	})

	// Expect the pull ref to keep the namespace, and the namespace to survive as
	// a cache directory.
	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull", "oci://registry.example.com/my-org/my-chart",
		"--destination", filepath.Join(cacheDir, "cache", "registry.example.com", "my-org"),
		"--version", "3.3.0").Return("", "", nil)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "registry.example.com",
		ChartName:      "my-org/my-chart",
		TargetRevision: "3.3.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)

	assert.NoError(t, err)
	assert.Equal(t,
		filepath.Join(cacheDir, "cache", "registry.example.com", "my-org", "my-chart-3.3.0*.tgz"),
		globbed,
		"the tarball helm writes is flat, so the namespace has to be a directory")
}

// TestDownloadHelmChart_OCINamespacesDoNotShareCache pins that two charts on one
// host sharing a name and a version are cached apart. A flat cache would let the
// first pull satisfy the second lookup and render the wrong chart.
func TestDownloadHelmChart_OCINamespacesDoNotShareCache(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)
	deps := ports.HelmDeps{CmdRunner: mockCmdRunner, Globber: mockGlobber}

	var globbed []string
	mockGlobber.EXPECT().Glob(gomock.Any()).DoAndReturn(func(pattern string) ([]string, error) {
		globbed = append(globbed, pattern)
		return []string{}, nil
	}).Times(2)

	for _, org := range []string{"team-a", "team-b"} {
		mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
			"pull", "oci://registry.example.com/"+org+"/redis",
			"--destination", filepath.Join(cacheDir, "cache", "registry.example.com", org),
			"--version", "1.0.0").Return("", "", nil)

		req := ports.ChartDownloadRequest{
			CacheDir:       filepath.Join(cacheDir, "cache"),
			RepoURL:        "registry.example.com",
			ChartName:      org + "/redis",
			TargetRevision: "1.0.0",
		}
		assert.NoError(t, helmChartProcessor.DownloadHelmChart(context.Background(), deps, req))
	}

	assert.Equal(t, []string{
		filepath.Join(cacheDir, "cache", "registry.example.com", "team-a", "redis-1.0.0*.tgz"),
		filepath.Join(cacheDir, "cache", "registry.example.com", "team-b", "redis-1.0.0*.tgz"),
	}, globbed, "each namespace needs its own cache entry")
}

func TestDownloadHelmChart_OCINamespacedRepoURLLogsInToHost(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

	staticProvider := NewStaticCredentialProvider([]models.RepoCredentials{
		{Url: "registry.example.com/my-org", Username: "robot", Password: "secret"},
	})
	deps := ports.HelmDeps{
		CmdRunner:           mockCmdRunner,
		Globber:             mockGlobber,
		CredentialProviders: []ports.CredentialProvider{staticProvider},
	}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)

	// Expect helm registry login to receive the host without the namespace.
	mockCmdRunner.EXPECT().RunWithStdin(gomock.Any(), "secret", "helm",
		"registry", "login",
		"registry.example.com",
		"--username", "robot",
		"--password-stdin").Return("", "", nil)

	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull", "oci://registry.example.com/my-org/my-chart",
		"--destination", gomock.Any(),
		"--version", "3.3.0").Return("", "", nil)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "registry.example.com/my-org",
		ChartName:      "my-chart",
		TargetRevision: "3.3.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.NoError(t, err)
}

// TestDownloadHelmChart_OCINamespacedRepoURLUsesHostCredential covers the
// documented setup: REPO_CREDS_* names the bare host while repoURL carries the
// namespace. Entries are matched exactly, so the host has to be tried too.
func TestDownloadHelmChart_OCINamespacedRepoURLUsesHostCredential(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
	cacheDir := t.TempDir()

	mockGlobber := mocks.NewMockGlobber(ctrl)
	mockCmdRunner := mocks.NewMockCmdRunner(ctrl)

	staticProvider := NewStaticCredentialProvider([]models.RepoCredentials{
		{Url: "registry.example.com", Username: "robot", Password: "secret"},
	})
	deps := ports.HelmDeps{
		CmdRunner:           mockCmdRunner,
		Globber:             mockGlobber,
		CredentialProviders: []ports.CredentialProvider{staticProvider},
	}

	mockGlobber.EXPECT().Glob(gomock.Any()).Return([]string{}, nil)

	mockCmdRunner.EXPECT().RunWithStdin(gomock.Any(), "secret", "helm",
		"registry", "login",
		"registry.example.com",
		"--username", "robot",
		"--password-stdin").Return("", "", nil)

	mockCmdRunner.EXPECT().Run(gomock.Any(), "helm",
		"pull", "oci://registry.example.com/my-org/my-chart",
		"--destination", gomock.Any(),
		"--version", "3.3.0").Return("", "", nil)

	req := ports.ChartDownloadRequest{
		CacheDir:       filepath.Join(cacheDir, "cache"),
		RepoURL:        "registry.example.com/my-org",
		ChartName:      "my-chart",
		TargetRevision: "3.3.0",
	}
	err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, req)
	assert.NoError(t, err)
}

// TestDownloadHelmChart_RejectsCachePathEscape pins that a traversal is
// refused before MkdirAll runs, so nothing is created outside the cache.
func TestDownloadHelmChart_RejectsCachePathEscape(t *testing.T) {
	tests := []struct {
		name      string
		repoURL   string
		chartName string
	}{
		{name: "chart traversal", repoURL: "registry.example.com", chartName: "../../outside/my-chart"},
		{name: "repoURL traversal", repoURL: "../../outside", chartName: "my-chart"},
		// These stay inside the cache, but cleaning would land them in another repository's slot.
		{name: "repoURL dot-dot into another slot", repoURL: "https://evil.example/../../charts.example.com", chartName: "redis"},
		{name: "repoURL dot segment", repoURL: "registry.example.com/./team", chartName: "redis"},
		{name: "chart dot-dot inside cache", repoURL: "registry.example.com", chartName: "team/../redis"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			helmChartProcessor := RealHelmChartProcessor{Log: logger.New("test")}
			baseDir := t.TempDir()
			cacheDir := filepath.Join(baseDir, "cache")

			// No Globber or CmdRunner expectations: the request must be refused
			// before either is reached.
			deps := ports.HelmDeps{CmdRunner: mocks.NewMockCmdRunner(ctrl), Globber: mocks.NewMockGlobber(ctrl)}

			err := helmChartProcessor.DownloadHelmChart(context.Background(), deps, ports.ChartDownloadRequest{
				CacheDir:       cacheDir,
				RepoURL:        tt.repoURL,
				ChartName:      tt.chartName,
				TargetRevision: "1.0.0",
			})

			assert.ErrorIs(t, err, ErrInvalidChartCachePath)
			escaped, statErr := os.Stat(filepath.Join(baseDir, "..", "outside"))
			assert.True(t, os.IsNotExist(statErr), "nothing may be created outside the cache, got %v", escaped)
		})
	}
}

func TestRegistryLoginHost(t *testing.T) {
	tests := []struct {
		name    string
		repoURL string
		want    string
	}{
		{name: "bare host", repoURL: "ghcr.io", want: "ghcr.io"},
		{name: "host with namespace", repoURL: "ghcr.io/my-org", want: "ghcr.io"},
		{name: "host with nested namespace", repoURL: "registry.example.com/a/b", want: "registry.example.com"},
		{name: "host with port", repoURL: "localhost:5000/my-org", want: "localhost:5000"},
		{name: "empty", repoURL: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, registryLoginHost(tt.repoURL))
		})
	}
}

func TestIsOCIRegistry(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{name: "HTTP URL", url: "https://charts.example.com", want: false},
		{name: "HTTP URL plain", url: "http://charts.example.com", want: false},
		{name: "ECR registry", url: "123456789012.dkr.ecr.us-east-1.amazonaws.com", want: true},
		{name: "GHCR", url: "ghcr.io/my-org", want: true},
		{name: "empty", url: "", want: false},
		{name: "hostname with http substring", url: "httpbin-charts.example.com", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isOCIRegistry(tt.url))
		})
	}
}

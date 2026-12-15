package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/codingsince1985/checksum"
	"github.com/hexops/gotextdiff"
	"github.com/hexops/gotextdiff/myers"
	"github.com/hexops/gotextdiff/span"
	"github.com/shini4i/argo-compare/internal/helpers"
	"github.com/shini4i/argo-compare/internal/ports"
	"github.com/spf13/afero"
)

// File captures the relative name and checksum of a rendered manifest.
type File struct {
	Name string
	Sha  string
}

// DiffOutput contains the unified diff for a single manifest.
type DiffOutput struct {
	File File
	Diff string
}

// ComparisonResult aggregates the additions, removals, and changes discovered.
type ComparisonResult struct {
	Added             []DiffOutput
	Removed           []DiffOutput
	Changed           []DiffOutput
	ValidationResults map[string]ports.ValidationResult // Validation results keyed by target (e.g., "src", "dst")
}

// IsEmpty reports whether there are no changes to present.
func (r ComparisonResult) IsEmpty() bool {
	return len(r.Added) == 0 && len(r.Removed) == 0 && len(r.Changed) == 0
}

// manifestGlobs match the rendered manifests under a directory tree. `helm template`
// keeps each template's file name, so both YAML extensions occur.
var manifestGlobs = []string{"*.yaml", "*.yml"}

// defaultOsFs is a cached instance of the OS filesystem to avoid repeated allocations.
var defaultOsFs = afero.NewOsFs()

// Compare analyses rendered manifest trees to produce diff results.
type Compare struct {
	Fs                 afero.Fs
	Globber            ports.Globber
	TmpDir             string
	PreserveHelmLabels bool
	Masker             ports.SensitiveDataMasker // Sanitizes manifest content prior to diffing.

	srcFiles     []File
	dstFiles     []File
	addedFiles   []File
	removedFiles []File
	diffFiles    []File
}

// fs returns the filesystem to use, defaulting to the cached OS filesystem if none is configured.
func (c *Compare) fs() afero.Fs {
	if c.Fs == nil {
		return defaultOsFs
	}
	return c.Fs
}

// Execute orchestrates the comparison of rendered manifests.
func (c *Compare) Execute() (ComparisonResult, error) {
	if err := c.prepareFiles(); err != nil {
		return ComparisonResult{}, err
	}

	c.generateFilesStatus()

	return c.buildResult()
}

// prepareFiles normalizes render outputs and populates source/destination file lists.
func (c *Compare) prepareFiles() error {
	if !c.PreserveHelmLabels {
		if err := c.stripHelmLabels(); err != nil {
			return err
		}
	}

	srcRoot := filepath.Join(c.TmpDir, "templates", TargetTypeSource)
	srcFiles, err := c.globManifests(srcRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		srcFiles = nil
	}
	c.srcFiles, err = c.processFiles(srcFiles, TargetTypeSource)
	if err != nil {
		return err
	}

	dstRoot := filepath.Join(c.TmpDir, "templates", TargetTypeDestination)
	dstFiles, err := c.globManifests(dstRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		dstFiles = nil
	}
	c.dstFiles, err = c.processFiles(dstFiles, TargetTypeDestination)
	if err != nil {
		return err
	}

	return nil
}

// globManifests returns every rendered manifest under root, at any depth, for
// each pattern in manifestGlobs. The first Globber error is returned unwrapped,
// so callers can still test it with os.IsNotExist.
func (c *Compare) globManifests(root string) ([]string, error) {
	var files []string
	for _, pattern := range manifestGlobs {
		matches, err := c.Globber.Glob(filepath.Join(root, "**", pattern))
		if err != nil {
			return nil, err
		}
		files = append(files, matches...)
	}
	return files, nil
}

// processFiles records manifest metadata for the supplied file set.
func (c *Compare) processFiles(files []string, filesType string) ([]File, error) {
	processedFiles := make([]File, 0, len(files))

	path := filepath.Join(c.TmpDir, "templates", filesType)

	for _, file := range files {
		sha256sum, err := checksum.SHA256sum(file)
		if err != nil {
			return nil, err
		}
		processedFiles = append(processedFiles, File{Name: strings.TrimPrefix(file, path), Sha: sha256sum})
	}

	return processedFiles, nil
}

// generateFilesStatus computes the sets of added, removed, and changed manifests.
func (c *Compare) generateFilesStatus() {
	srcFileMap := make(map[string]File)
	for _, srcFile := range c.srcFiles {
		srcFileMap[srcFile.Name] = srcFile
	}

	dstFileMap := make(map[string]File)
	for _, dstFile := range c.dstFiles {
		dstFileMap[dstFile.Name] = dstFile
	}

	for fileName, srcFile := range srcFileMap {
		if _, found := dstFileMap[fileName]; !found {
			c.addedFiles = append(c.addedFiles, srcFile)
		}
	}

	for fileName, dstFile := range dstFileMap {
		if srcFile, found := srcFileMap[fileName]; found {
			if srcFile.Sha != dstFile.Sha {
				c.diffFiles = append(c.diffFiles, srcFile)
			}
		} else {
			c.removedFiles = append(c.removedFiles, dstFile)
		}
	}
}

// buildResult produces the final comparison result with generated diffs.
func (c *Compare) buildResult() (ComparisonResult, error) {
	added, err := c.generateDiffs(c.addedFiles)
	if err != nil {
		return ComparisonResult{}, err
	}

	removed, err := c.generateDiffs(c.removedFiles)
	if err != nil {
		return ComparisonResult{}, err
	}

	changed, err := c.generateDiffs(c.diffFiles)
	if err != nil {
		return ComparisonResult{}, err
	}

	return ComparisonResult{
		Added:   added,
		Removed: removed,
		Changed: changed,
	}, nil
}

// generateDiffs collects unified diff outputs for each provided file.
func (c *Compare) generateDiffs(files []File) ([]DiffOutput, error) {
	outputs := make([]DiffOutput, 0, len(files))

	for _, f := range files {
		diff, err := c.generateDiff(f)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, DiffOutput{File: f, Diff: diff})
	}

	return outputs, nil
}

// generateDiff creates the unified diff for a single manifest entry.
func (c *Compare) generateDiff(f File) (string, error) {
	dstFilePath := filepath.Join(c.TmpDir, "templates", TargetTypeDestination, f.Name)
	srcFilePath := filepath.Join(c.TmpDir, "templates", TargetTypeSource, f.Name)

	srcFile, err := c.readFileContent(srcFilePath)
	if err != nil {
		return "", err
	}
	dstFile, err := c.readFileContent(dstFilePath)
	if err != nil {
		return "", err
	}

	if c.Masker != nil {
		srcFile, err = c.applyMask(srcFile)
		if err != nil {
			return "", err
		}
		dstFile, err = c.applyMask(dstFile)
		if err != nil {
			return "", err
		}
	}

	edits := myers.ComputeEdits(span.URIFromPath(srcFilePath), string(dstFile), string(srcFile))

	return fmt.Sprint(gotextdiff.ToUnified(srcFilePath, dstFilePath, string(dstFile), edits)), nil
}

// applyMask redacts sensitive manifest data when a masker dependency is configured.
func (c *Compare) applyMask(content []byte) ([]byte, error) {
	masked, changed, err := c.Masker.Mask(content)
	if err != nil {
		return nil, fmt.Errorf("mask manifest content: %w", err)
	}
	if !changed {
		return content, nil
	}
	return masked, nil
}

// stripHelmLabels removes Helm-managed metadata that would otherwise produce noisy diffs.
func (c *Compare) stripHelmLabels() error {
	helmFiles, err := c.globManifests(c.TmpDir)
	if err != nil {
		return err
	}

	for _, helmFile := range helmFiles {
		desiredState, err := helpers.StripHelmLabels(helmFile)
		if err != nil {
			return err
		}
		if err := helpers.WriteToFile(c.fs(), helmFile, desiredState); err != nil {
			return err
		}
	}

	return nil
}

// readFileContent loads file contents while tolerating missing files.
func (c *Compare) readFileContent(path string) ([]byte, error) {
	data, err := afero.ReadFile(c.fs(), path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

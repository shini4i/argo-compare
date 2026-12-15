package helpers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shini4i/argo-compare/internal/testfixtures"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetEnv(t *testing.T) {
	// Test case 1: Check if an existing environment variable is retrieved
	expectedValue := "test value"
	t.Setenv("TEST_KEY", expectedValue)

	actualValue := GetEnv("TEST_KEY", "fallback")
	assert.Equal(t, expectedValue, actualValue)

	// Test case 2: Check if a missing environment variable falls back to the default value
	expectedValue = "fallback"
	actualValue = GetEnv("MISSING_KEY", expectedValue)
	assert.Equal(t, expectedValue, actualValue)
}

func TestStripHelmLabels(t *testing.T) {
	tmpDir := t.TempDir()
	sourcePath := filepath.Join(tmpDir, "deployment.yaml")
	require.NoError(t, os.WriteFile(sourcePath, []byte(testfixtures.HelmDeploymentWithManagedLabels), 0o644))

	fileContent, err := StripHelmLabels(sourcePath)

	assert.NoError(t, err)
	assert.Equal(t, testfixtures.HelmDeploymentStripped, string(fileContent))

	// We want to be sure that the function returns an error if the file cannot be read
	_, err = StripHelmLabels(filepath.Join(tmpDir, "missing.yaml"))
	assert.Error(t, err)
}

func TestWriteToFile(t *testing.T) {
	fs := afero.NewMemMapFs()

	// Test case 1: Check the successful case
	filePath := "output.txt"

	// Call the function to write data to file
	err := WriteToFile(fs, filePath, []byte(testfixtures.HelmDeploymentStripped))
	assert.NoError(t, err)

	// Read the written file
	writtenData, err := afero.ReadFile(fs, filePath)
	assert.NoError(t, err)

	// Compare the written data with the test data
	assert.Equal(t, testfixtures.HelmDeploymentStripped, string(writtenData))

	// Cleanup: Remove the written file
	err = fs.Remove(filePath)
	assert.NoError(t, err)

	// Test case 2: Check the error case (we should get an error if the file cannot be written)
	fs = afero.NewReadOnlyFs(fs)

	filePath = "invalid/output.txt"
	err = WriteToFile(fs, filePath, []byte(testfixtures.HelmDeploymentStripped))
	assert.Error(t, err)
}

func TestCreateTempFile(t *testing.T) {
	t.Run("create and write successful", func(t *testing.T) {
		// Create a new in-memory filesystem
		fs := afero.NewMemMapFs()

		// Run the function to test
		file, err := CreateTempFile(fs, "test content")
		assert.NoError(t, err)

		// Check that the file contains the expected content
		content, err := afero.ReadFile(fs, file.Name())
		assert.NoError(t, err)
		assert.Equal(t, "test content", string(content))
	})

	t.Run("failed to create file", func(t *testing.T) {
		// Create a read-only in-memory filesystem
		fs := afero.NewReadOnlyFs(afero.NewMemMapFs())

		// Run the function to test
		_, err := CreateTempFile(fs, "test content")

		// assert error to contain the expected message
		assert.Contains(t, err.Error(), "failed to create temporary file")
	})
}

func TestDefaultRetryConfig(t *testing.T) {
	cfg := DefaultRetryConfig()
	assert.Equal(t, 3, cfg.MaxAttempts)
	assert.Equal(t, 1*time.Second, cfg.InitialDelay)
	assert.Equal(t, 10*time.Second, cfg.MaxDelay)
	assert.Equal(t, 2.0, cfg.Multiplier)
}

func TestWithRetrySucceedsFirstAttempt(t *testing.T) {
	attempts := 0
	cfg := RetryConfig{
		MaxAttempts:  3,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   2.0,
	}

	err := WithRetry(context.Background(), cfg, func() error {
		attempts++
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 1, attempts)
}

func TestWithRetrySucceedsAfterRetries(t *testing.T) {
	attempts := 0
	cfg := RetryConfig{
		MaxAttempts:  5,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   2.0,
	}

	err := WithRetry(context.Background(), cfg, func() error {
		attempts++
		if attempts < 3 {
			return errors.New("temporary failure")
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 3, attempts)
}

func TestWithRetryExhaustsAttempts(t *testing.T) {
	attempts := 0
	cfg := RetryConfig{
		MaxAttempts:  3,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   2.0,
	}

	expectedErr := errors.New("persistent failure")
	err := WithRetry(context.Background(), cfg, func() error {
		attempts++
		return expectedErr
	})

	require.Error(t, err)
	assert.Equal(t, expectedErr, err)
	assert.Equal(t, 3, attempts)
}

func TestWithRetryRespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	cfg := RetryConfig{
		MaxAttempts:  10,
		InitialDelay: 100 * time.Millisecond,
		MaxDelay:     1 * time.Second,
		Multiplier:   2.0,
	}

	// Cancel context after a short delay
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	err := WithRetry(ctx, cfg, func() error {
		attempts++
		return errors.New("keep failing")
	})

	require.Error(t, err)
	assert.Equal(t, context.Canceled, err)
	// Should have stopped early due to cancellation
	assert.Less(t, attempts, cfg.MaxAttempts)
}

func TestWithRetryHandlesInvalidConfig(t *testing.T) {
	attempts := 0

	// Test with MaxAttempts < 1 (should be normalized to 1)
	cfg := RetryConfig{
		MaxAttempts:  0,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   0.5, // Less than 1, should be normalized to 1
	}

	err := WithRetry(context.Background(), cfg, func() error {
		attempts++
		return errors.New("failure")
	})

	require.Error(t, err)
	assert.Equal(t, 1, attempts) // Should only attempt once
}

func TestWithRetryStopsOnPermanentError(t *testing.T) {
	attempts := 0
	cfg := RetryConfig{
		MaxAttempts:  5,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   2.0,
	}

	permanentErr := WrapPermanent(errors.New("client error - do not retry"))
	err := WithRetry(context.Background(), cfg, func() error {
		attempts++
		return permanentErr
	})

	require.Error(t, err)
	assert.True(t, IsPermanent(err))
	assert.Equal(t, 1, attempts) // Should only attempt once due to permanent error
}

func TestWrapPermanentNil(t *testing.T) {
	err := WrapPermanent(nil)
	assert.Nil(t, err)
}

func TestIsPermanent(t *testing.T) {
	regularErr := errors.New("regular error")
	permanentErr := WrapPermanent(errors.New("permanent error"))

	assert.False(t, IsPermanent(nil))
	assert.False(t, IsPermanent(regularErr))
	assert.True(t, IsPermanent(permanentErr))
}

func TestPermanentErrorUnwrap(t *testing.T) {
	originalErr := errors.New("original error")
	permanentErr := WrapPermanent(originalErr)

	// Test that we can unwrap to get the original error
	var permErr *PermanentError
	require.True(t, errors.As(permanentErr, &permErr))
	assert.Equal(t, originalErr, permErr.Unwrap())
}

func TestWithRetryCallsOnRetryOnlyWhenAnotherAttemptFollows(t *testing.T) {
	type retryCall struct {
		attempt int
		err     string
		delay   time.Duration
	}
	var calls []retryCall
	cfg := RetryConfig{
		MaxAttempts:  3,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   2.0,
		OnRetry: func(attempt int, err error, delay time.Duration) {
			calls = append(calls, retryCall{attempt: attempt, err: err.Error(), delay: delay})
		},
	}

	attempts := 0
	err := WithRetry(context.Background(), cfg, func() error {
		attempts++
		return fmt.Errorf("failure %d", attempts)
	})

	require.Error(t, err)
	assert.Equal(t, []retryCall{
		{attempt: 1, err: "failure 1", delay: 1 * time.Millisecond},
		{attempt: 2, err: "failure 2", delay: 2 * time.Millisecond},
	}, calls, "the last failed attempt must not be reported as a retry")
}

func TestWithRetryDoesNotCallOnRetryForPermanentError(t *testing.T) {
	called := false
	cfg := RetryConfig{
		MaxAttempts:  3,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   2.0,
		OnRetry:      func(int, error, time.Duration) { called = true },
	}

	err := WithRetry(context.Background(), cfg, func() error {
		return WrapPermanent(errors.New("do not retry"))
	})

	require.Error(t, err)
	assert.False(t, called)
}

func TestNextDelay(t *testing.T) {
	cases := []struct {
		name       string
		delay      time.Duration
		multiplier float64
		want       time.Duration
	}{
		{name: "grows below the cap", delay: 1 * time.Millisecond, multiplier: 2, want: 2 * time.Millisecond},
		{name: "capped at MaxDelay", delay: 8 * time.Millisecond, multiplier: 2, want: 10 * time.Millisecond},
		{name: "multiplier of one keeps the delay", delay: 5 * time.Millisecond, multiplier: 1, want: 5 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := RetryConfig{MaxDelay: 10 * time.Millisecond, Multiplier: tc.multiplier}
			assert.Equal(t, tc.want, nextDelay(tc.delay, cfg))
		})
	}
}

func TestWithRetryDoesNotCallOnRetryAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	called := false
	cfg := RetryConfig{
		MaxAttempts:  3,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   2.0,
		OnRetry:      func(int, error, time.Duration) { called = true },
	}

	err := WithRetry(ctx, cfg, func() error {
		cancel()
		return errors.New("interrupted")
	})

	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, called, "a cancelled run must not announce a retry")
}

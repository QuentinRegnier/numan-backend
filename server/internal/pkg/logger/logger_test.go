package logger

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitLogger_StdoutOnlyInReleaseOrWhenDisabled(t *testing.T) {
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "should-not-exist.log")

	t.Setenv("LOG_TO_FILE", "false")
	t.Setenv("LOG_FILE_PATH", logFile)

	InitLogger()
	Log.Info().Msg("stdout only test")
	CloseLogger()

	assert.False(t, hasAsyncWriter)
	_, err := os.Stat(logFile)
	assert.True(t, os.IsNotExist(err), "no log file should be created when LOG_TO_FILE=false")

	// Also verify default release mode disables disk logging
	t.Setenv("LOG_TO_FILE", "")
	t.Setenv("GIN_MODE", "release")
	assert.False(t, shouldLogToFile())
}

func TestInitLogger_FileEnabledWritesAndClosesCleanly(t *testing.T) {
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "numan-test.log")

	t.Setenv("LOG_TO_FILE", "true")
	t.Setenv("LOG_FILE_PATH", logFile)

	InitLogger()
	assert.True(t, hasAsyncWriter)
	Log.Info().Msg("file logger test message")
	CloseLogger()
	assert.False(t, hasAsyncWriter)

	// Calling CloseLogger twice must be a safe no-op
	CloseLogger()

	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), "file logger test message")
}

func TestWriteStderrDiagnostic(t *testing.T) {
	origStderr := os.Stderr
	t.Cleanup(func() {
		os.Stderr = origStderr
	})

	t.Run("writes formatted diagnostic to stderr", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer func() {
			if closeErr := r.Close(); closeErr != nil {
				t.Errorf("failed to close pipe reader: %v", closeErr)
			}
		}()

		os.Stderr = w
		writeStderrDiagnostic("diagnostic test: %d dropped\n", 7)
		require.NoError(t, w.Close())

		buf := make([]byte, 128)
		n, readErr := r.Read(buf)
		require.NoError(t, readErr)
		assert.Equal(t, "diagnostic test: 7 dropped\n", string(buf[:n]))
	})

	t.Run("handles closed stderr safely without panicking", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.NoError(t, w.Close())

		os.Stderr = w
		assert.NotPanics(t, func() {
			writeStderrDiagnostic("should not panic: %s\n", "closed")
		})
	})
}

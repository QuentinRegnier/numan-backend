package logger

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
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

func TestParseLogLevel(t *testing.T) {
	tests := []struct {
		raw      string
		expected zerolog.Level
	}{
		{"debug", zerolog.DebugLevel},
		{" DEBUG ", zerolog.DebugLevel},
		{"info", zerolog.InfoLevel},
		{"", zerolog.InfoLevel},
		{"warn", zerolog.WarnLevel},
		{"warning", zerolog.WarnLevel},
		{"error", zerolog.ErrorLevel},
		{"unknown", zerolog.InfoLevel},
	}

	for _, tc := range tests {
		assert.Equal(t, tc.expected, parseLogLevel(tc.raw), "raw=%q", tc.raw)
	}
}

func TestBuildLogger_NeverSamplesErrorsAndHonorsLevel(t *testing.T) {
	t.Run("100 percent of ERROR logs are emitted while INFO is burst-sampled", func(t *testing.T) {
		var errBuf bytes.Buffer
		errLog := buildLogger(&errBuf, zerolog.InfoLevel, "api_node", "eu-west-1")
		for i := 0; i < 200; i++ {
			errLog.Error().Int("i", i).Msg("critical_failure")
		}
		errLines := strings.Split(strings.TrimSpace(errBuf.String()), "\n")
		assert.Len(t, errLines, 200, "ERROR logs must never be dropped by sampling")

		var first map[string]any
		require.NoError(t, json.Unmarshal([]byte(errLines[0]), &first))
		assert.Equal(t, "numan-backend", first["service"])
		assert.Equal(t, "api_node", first["server_role"])
		assert.Equal(t, "eu-west-1", first["datacenter"])

		var infoBuf bytes.Buffer
		infoLog := buildLogger(&infoBuf, zerolog.InfoLevel, "", "")
		for i := 0; i < 200; i++ {
			infoLog.Info().Int("i", i).Msg("routine_event")
		}
		infoLines := strings.Split(strings.TrimSpace(infoBuf.String()), "\n")
		assert.Less(t, len(infoLines), 200, "INFO burst should be sampled after burst quota")
		assert.GreaterOrEqual(t, len(infoLines), 50, "INFO burst should allow initial burst quota")
	})

	t.Run("LOG_LEVEL filters out lower severity logs", func(t *testing.T) {
		var buf bytes.Buffer
		l := buildLogger(&buf, parseLogLevel("warn"), "", "")
		l.Debug().Msg("debug_event")
		l.Info().Msg("info_event")
		l.Warn().Msg("warn_event")
		l.Error().Msg("error_event")

		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		require.Len(t, lines, 2)

		var first, second map[string]any
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
		require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))
		assert.Equal(t, "warn", first["level"])
		assert.Equal(t, "error", second["level"])
	})

	t.Run("SetServiceMeta updates global metadata without duplicating keys", func(t *testing.T) {
		var buf bytes.Buffer
		origLog := Log
		origOut := currentOutput
		origLevel := currentLevel
		origRole := serviceRole
		origDC := datacenterID
		t.Cleanup(func() {
			loggerMu.Lock()
			Log = origLog
			currentOutput = origOut
			currentLevel = origLevel
			serviceRole = origRole
			datacenterID = origDC
			loggerMu.Unlock()
		})

		loggerMu.Lock()
		currentOutput = &buf
		currentLevel = zerolog.InfoLevel
		loggerMu.Unlock()

		SetServiceMeta("monolith", "dc-paris-1")
		SetServiceMeta("worker_node", "dc-fra-2")
		Log.Info().Msg("meta_check")

		raw := buf.String()
		assert.Equal(t, 1, strings.Count(raw, `"server_role"`))
		assert.Equal(t, 1, strings.Count(raw, `"datacenter"`))

		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(raw)), &entry))
		assert.Equal(t, "numan-backend", entry["service"])
		assert.Equal(t, "worker_node", entry["server_role"])
		assert.Equal(t, "dc-fra-2", entry["datacenter"])
	})
}

package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/admin/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingWriter struct{}

func (failingWriter) Write(_ []byte) (int, error) {
	return 0, numan_error.New("simulated stdout failure")
}

func TestDisplayReport(t *testing.T) {
	t.Run("formats forensic report to stdout writer", func(t *testing.T) {
		var buf bytes.Buffer
		ts := time.Date(2026, 11, 27, 15, 4, 5, 0, time.UTC)
		err := displayReport(&buf, &service.WatermarkReport{
			OriginalAuthorID: "42",
			PostID:           "8899",
			CulpritID:        "105",
			LeakTimestamp:    ts,
		})
		require.NoError(t, err)
		out := buf.String()
		assert.Contains(t, out, "RÉSULTAT DE L'INVESTIGATION")
		assert.Contains(t, out, "Auteur Original : 42")
		assert.Contains(t, out, "ID du Post      : 8899")
		assert.Contains(t, out, "COUPABLE (User) : 105")
		assert.Contains(t, out, "Date du vol     : 27/11/2026 à 15:04:05")
	})

	t.Run("nil report returns typed internal AppError", func(t *testing.T) {
		var buf bytes.Buffer
		err := displayReport(&buf, nil)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
	})

	t.Run("failing writer returns typed internal AppError", func(t *testing.T) {
		err := displayReport(failingWriter{}, &service.WatermarkReport{
			OriginalAuthorID: "1",
			PostID:           "2",
			CulpritID:        "3",
			LeakTimestamp:    time.Unix(1700000000, 0),
		})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
	})
}

func TestRunForensicCLI(t *testing.T) {
	ctx := context.Background()

	t.Run("missing file returns CodeFileReadError", func(t *testing.T) {
		var buf bytes.Buffer
		err := runForensicCLI(ctx, filepath.Join(t.TempDir(), "does-not-exist.avif"), &buf)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeFileReadError, appErr.Code)
	})

	t.Run("invalid image propagates AppError from ExtractForensicData without double-wrapping", func(t *testing.T) {
		badFile := filepath.Join(t.TempDir(), "corrupt.avif")
		require.NoError(t, os.WriteFile(badFile, []byte("not-a-valid-image"), 0o600))

		var buf bytes.Buffer
		err := runForensicCLI(ctx, badFile, &buf)
		require.Error(t, err)
		assert.Contains(t, buf.String(), "Analyse forensique en cours")

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

		nested, hasNested := numan_error.AsAppError(appErr.Err)
		assert.False(t, hasNested, "AppError from service.ExtractForensicData must not be double-wrapped")
		assert.Nil(t, nested)
	})

	t.Run("failing progress writer returns typed internal AppError", func(t *testing.T) {
		sampleFile := filepath.Join(t.TempDir(), "sample.avif")
		require.NoError(t, os.WriteFile(sampleFile, []byte("data"), 0o600))

		err := runForensicCLI(ctx, sampleFile, failingWriter{})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
	})
}

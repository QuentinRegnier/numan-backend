package media_models_test

import (
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildBlobStoragePath(t *testing.T) {
	validSHA := strings.Repeat("a1", 32)
	got, err := media_models.BuildBlobStoragePath(strings.ToUpper(validSHA), "AVIF")
	require.NoError(t, err)
	assert.Equal(t, "blobs/v1/a1/a1/"+validSHA+".avif", got)

	_, errShort := media_models.BuildBlobStoragePath("abcd", "avif")
	require.Error(t, errShort)

	_, errNonHex := media_models.BuildBlobStoragePath(strings.Repeat("zz", 32), "avif")
	require.Error(t, errNonHex)

	_, errFmt := media_models.BuildBlobStoragePath(validSHA, "exe")
	require.Error(t, errFmt)
}

func TestMediaBlobPayload_Validate(t *testing.T) {
	validSHA := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	valid := func() media_models.MediaBlobPayload {
		return media_models.MediaBlobPayload{
			ID:            1001,
			SHA256:        validSHA,
			StoragePath:   "blobs/v1/01/23/" + validSHA + ".avif",
			SizeBytes:     4096,
			Format:        "avif",
			Width:         1280,
			Height:        720,
			StorageStatus: variables.MediaBlobStatusActive,
			RefCount:      1,
			CreatedAt:     1700000000000,
			UpdatedAt:     1700000000000,
		}
	}

	b := valid()
	require.NoError(t, b.Validate())

	var nilBlob *media_models.MediaBlobPayload
	require.Error(t, nilBlob.Validate())

	cases := []struct {
		name   string
		mutate func(*media_models.MediaBlobPayload)
	}{
		{"zero_id", func(p *media_models.MediaBlobPayload) { p.ID = 0 }},
		{"bad_sha256", func(p *media_models.MediaBlobPayload) { p.SHA256 = "not-a-sha" }},
		{"empty_path", func(p *media_models.MediaBlobPayload) { p.StoragePath = "   " }},
		{"traversal_path", func(p *media_models.MediaBlobPayload) { p.StoragePath = "../secret.avif" }},
		{"zero_size", func(p *media_models.MediaBlobPayload) { p.SizeBytes = 0 }},
		{"empty_format", func(p *media_models.MediaBlobPayload) { p.Format = "" }},
		{"zero_width", func(p *media_models.MediaBlobPayload) { p.Width = 0 }},
		{"zero_height", func(p *media_models.MediaBlobPayload) { p.Height = 0 }},
		{"invalid_status", func(p *media_models.MediaBlobPayload) { p.StorageStatus = 99 }},
		{"negative_ref_count", func(p *media_models.MediaBlobPayload) { p.RefCount = -1 }},
		{"negative_grace_until", func(p *media_models.MediaBlobPayload) { p.GraceUntil = -1 }},
		{"negative_purge_claimed_at", func(p *media_models.MediaBlobPayload) { p.PurgeClaimedAt = -1 }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := valid()
			tc.mutate(&p)
			require.Error(t, p.Validate())
		})
	}
}

func TestMediaPayload_BlobIDValidation(t *testing.T) {
	m := media_models.MediaPayload{
		ID:          10,
		OwnerID:     20,
		BlobID:      -1,
		StoragePath: "blobs/v1/aa/bb/test.avif",
		Visibility:  variables.MediaVisibilityPending,
	}
	require.Error(t, m.Validate())

	m.BlobID = 0
	require.NoError(t, m.Validate())

	m.BlobID = 999
	require.NoError(t, m.Validate())
}

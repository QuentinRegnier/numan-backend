package mongo

import (
	"context"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"go.mongodb.org/mongo-driver/bson"
)

// MongoGetMediaBlobByID récupère un blob physique par son blob_id depuis MongoDB (L2).
func MongoGetMediaBlobByID(ctx context.Context, blobID int64) (media_models.MediaBlobPayload, error) {
	if MediaBlobs == nil {
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'MediaBlobs' is not initialized"),
		)
	}
	docs, err := MediaBlobs.GetContext(ctx, map[string]any{"id": blobID}, nil)
	if err != nil {
		return media_models.MediaBlobPayload{}, err
	}
	if len(docs) == 0 {
		return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Blob média introuvable (Storage L2).",
			numan_error.New("media blob not found in Warm Storage (L2)"),
		)
	}
	var b media_models.MediaBlobPayload
	if err := cursorDocToMediaBlob(docs[0], &b); err != nil {
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder le blob média (Storage L2).",
			err,
		)
	}
	return b, nil
}

// MongoGetMediaBlobBySHA256 récupère un blob physique par son empreinte SHA-256 depuis MongoDB (L2).
func MongoGetMediaBlobBySHA256(ctx context.Context, sha256Hex string) (media_models.MediaBlobPayload, error) {
	if MediaBlobs == nil {
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'MediaBlobs' is not initialized"),
		)
	}
	normSHA := strings.ToLower(strings.TrimSpace(sha256Hex))
	docs, err := MediaBlobs.GetContext(ctx, map[string]any{"sha256": normSHA}, nil)
	if err != nil {
		return media_models.MediaBlobPayload{}, err
	}
	if len(docs) == 0 {
		return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Blob média introuvable (Storage L2).",
			numan_error.New("media blob not found by sha256 in Warm Storage (L2)"),
		)
	}
	var b media_models.MediaBlobPayload
	if err := cursorDocToMediaBlob(docs[0], &b); err != nil {
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder le blob média (Storage L2).",
			err,
		)
	}
	return b, nil
}

// MongoDeleteMediaBlobsByIDs supprime définitivement un lot de blobs physiques depuis MongoDB (L2) après confirmation S3 + L3.
func MongoDeleteMediaBlobsByIDs(ids []int64) error {
	if MediaBlobs == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'MediaBlobs' is not initialized"),
		)
	}
	if len(ids) == 0 {
		return nil
	}
	filter := map[string]any{"id": map[string]any{"$in": ids}}
	return MediaBlobs.Delete(filter)
}

func cursorDocToMediaBlob(doc map[string]any, out *media_models.MediaBlobPayload) error {
	raw, err := bson.Marshal(doc)
	if err != nil {
		return err
	}
	return bson.Unmarshal(raw, out)
}

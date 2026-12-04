package mongo

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infraMongo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/mongo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncPingMongo_NilClientReturnsError(t *testing.T) {
	orig := infraMongo.MongoClient
	infraMongo.MongoClient = nil
	t.Cleanup(func() { infraMongo.MongoClient = orig })

	err := FuncPingMongo(context.Background())
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusServiceUnavailable, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeDatabaseError, appErr.Code)
	assert.NotNil(t, appErr.Unwrap())
}

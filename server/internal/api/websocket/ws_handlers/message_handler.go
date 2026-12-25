package ws_handlers

import (
	"context"
	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
)

func HandleCreateMessage(ctx context.Context, callerID int64, rawPayload []byte) (any, error) {
	var input message_models.CreateMessageInput
	if err := json.Unmarshal(rawPayload, &input); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload invalide.", err)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by CreateMessageInput.Validate; propagate it without wrapping again.
		return nil, err
	}

	output, err := message_service.CreateMessage(ctx, callerID, input.ConversationID, input, false)
	if err != nil {
		// Error already wrapped by message_service.CreateMessage; propagate it without wrapping again.
		return nil, err
	}

	// ICI on retourne la structure complète au lieu du map codé en dur !
	return output, nil
}

func HandleUpdateMessage(ctx context.Context, callerID int64, rawPayload []byte) (any, error) {
	var input message_models.UpdateMessageInput
	if err := json.Unmarshal(rawPayload, &input); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload invalide.", err)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by UpdateMessageInput.Validate; propagate it without wrapping again.
		return nil, err
	}

	output, err := message_service.UpdateMessage(ctx, callerID, input)
	if err != nil {
		// Error already wrapped by message_service.UpdateMessage; propagate it without wrapping again.
		return nil, err
	}

	// ICI on retourne la structure complète au lieu du map codé en dur !
	return output, nil
}

func HandleDeleteMessage(ctx context.Context, callerID int64, rawPayload []byte) (any, error) {
	var input message_models.DeleteMessageInput
	if err := json.Unmarshal(rawPayload, &input); err != nil {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload invalide.", err)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by DeleteMessageInput.Validate; propagate it without wrapping again.
		return nil, err
	}

	output, err := message_service.DeleteMessage(ctx, callerID, input)
	if err != nil {
		// Error already wrapped by message_service.DeleteMessage; propagate it without wrapping again.
		return nil, err
	}

	// ICI on retourne la structure complète au lieu du map codé en dur !
	return output, nil
}

func HandleReactMessage(ctx context.Context, callerID int64, rawPayload []byte) error {
	var input message_models.ReactMessageInput
	if err := json.Unmarshal(rawPayload, &input); err != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload invalide.", err)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by ReactMessageInput.Validate; propagate it without wrapping again.
		return err
	}

	// Error already wrapped by message_service.ReactToMessage; propagate it without wrapping again.
	return message_service.ReactToMessage(ctx, callerID, input)
}

func HandleUnreactMessage(ctx context.Context, callerID int64, rawPayload []byte) error {
	var input message_models.UnreactMessageInput
	if err := json.Unmarshal(rawPayload, &input); err != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload invalide.", err)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by UnreactMessageInput.Validate; propagate it without wrapping again.
		return err
	}

	// Error already wrapped by message_service.UnreactToMessage; propagate it without wrapping again.
	return message_service.UnreactToMessage(ctx, callerID, input)
}

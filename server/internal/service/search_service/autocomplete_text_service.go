package search_service

import (
	"context"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : AUTOCOMPLÉTION GLOBALE (UTILISATEURS & COMMUNAUTÉS)
// ############################################################################

func AutocompleteText(ctx context.Context, callerID int64, input search_models.AutocompleteTextInput) (search_models.AutocompleteTextOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by search_models.AutocompleteTextInput.Validate; propagate it without wrapping again.
		return search_models.AutocompleteTextOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = variables.DefaultGlobalSearchLimit
		if input.Limit <= 0 {
			input.Limit = 10
		}
	}

	autocompleteOutput := search_models.AutocompleteTextOutput{
		Users:       search_models.UserSearchOutput{Users: make([]auth_models.UserLiteView, 0)},
		Communities: search_models.CommunitySearchOutput{Communities: make([]conversation_models.CommunityLiteView, 0)},
	}

	// ── ÉTAPE 1 : RECHERCHE PARALLÈLE UTILISATEURS & COMMUNAUTÉS (CACHE L1) ─
	usersSearchInput := search_models.UserSearchInput{
		Prefix: input.Query,
		Limit:  input.Limit,
		Offset: input.Offset,
	}
	communitiesSearchInput := search_models.CommunitySearchInput{
		Prefix: input.Query,
		Limit:  input.Limit,
		Offset: input.Offset,
	}

	var (
		usersOutput       search_models.UserSearchOutput
		errUsers          error
		communitiesOutput search_models.CommunitySearchOutput
		errCommunities    error
		wg                sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		communitiesOutput, errCommunities = searchCommunities(ctx, callerID, communitiesSearchInput)
	}()
	usersOutput, errUsers = searchUsers(ctx, callerID, usersSearchInput)
	wg.Wait()

	if errUsers != nil {
		if appErr, ok := numan_error.AsAppError(errUsers); ok && appErr.HTTPStatus < http.StatusInternalServerError {
			// Error already wrapped by searchUsers; propagate it without wrapping again.
			return search_models.AutocompleteTextOutput{}, errUsers
		}
		numan_log.Warn(ctx).Err(errUsers).Msg("autocomplete_users_partial_failed")
	} else {
		autocompleteOutput.Users = usersOutput
	}

	if errCommunities != nil {
		if appErr, ok := numan_error.AsAppError(errCommunities); ok && appErr.HTTPStatus < http.StatusInternalServerError {
			// Error already wrapped by searchCommunities; propagate it without wrapping again.
			return search_models.AutocompleteTextOutput{}, errCommunities
		}
		numan_log.Warn(ctx).Err(errCommunities).Msg("autocomplete_communities_partial_failed")
	} else {
		autocompleteOutput.Communities = communitiesOutput
	}

	if errUsers != nil && errCommunities != nil {
		// Error already wrapped by searchUsers; propagate it without wrapping again.
		return search_models.AutocompleteTextOutput{}, errUsers
	}

	return autocompleteOutput, nil
}

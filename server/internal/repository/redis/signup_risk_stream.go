package redis

import (
	"context"
	"strconv"
	"strings"
	"time"

	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	goredis "github.com/redis/go-redis/v9"
)

// SignupRiskStreamMessage représente un événement de réveil reçu depuis le Redis Stream NL-6.
type SignupRiskStreamMessage struct {
	StreamID string
	UserID   int64
}

// XAddSignupRiskEval publie l'identifiant d'un nouvel inscrit sur le Redis Stream Tier 1 Core
// afin de réveiller immédiatement le worker EvaluateSignupRisk pendant le paywall (NL-6).
// PostgreSQL reste la source durable de vérité en cas de perte du Stream.
func XAddSignupRiskEval(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return nil
	}
	client := redisgo.CoreClient()
	if client == nil {
		return nil
	}
	return client.XAdd(ctx, &goredis.XAddArgs{
		Stream: variables.SignupRiskStreamKey,
		MaxLen: 100000,
		Approx: true,
		Values: map[string]any{
			"user_id": strconv.FormatInt(userID, 10),
		},
	}).Err()
}

// EnsureSignupRiskStreamGroup crée le consumer group du stream NL-6 de manière idempotente (BUSYGROUP ignoré).
func EnsureSignupRiskStreamGroup(ctx context.Context) error {
	client := redisgo.CoreClient()
	if client == nil {
		return nil
	}
	err := client.XGroupCreateMkStream(ctx, variables.SignupRiskStreamKey, variables.SignupRiskStreamGroup, "$").Err()
	if err != nil && strings.Contains(err.Error(), "BUSYGROUP") {
		return nil
	}
	return err
}

// XReadGroupSignupRiskEval lit un lot de messages depuis le Redis Stream NL-6.
func XReadGroupSignupRiskEval(ctx context.Context, consumer string, count int64, block time.Duration) ([]SignupRiskStreamMessage, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return nil, nil
	}
	streams, err := client.XReadGroup(ctx, &goredis.XReadGroupArgs{
		Group:    variables.SignupRiskStreamGroup,
		Consumer: consumer,
		Streams:  []string{variables.SignupRiskStreamKey, ">"},
		Count:    count,
		Block:    block,
	}).Result()
	if err != nil {
		if err == goredis.Nil {
			return nil, nil
		}
		return nil, err
	}

	out := make([]SignupRiskStreamMessage, 0, count)
	for _, st := range streams {
		for _, msg := range st.Messages {
			rawUID, ok := msg.Values["user_id"]
			if !ok {
				continue
			}
			var uid int64
			switch v := rawUID.(type) {
			case string:
				uid, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			case []byte:
				uid, _ = strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64)
			case int64:
				uid = v
			}
			if uid > 0 {
				out = append(out, SignupRiskStreamMessage{
					StreamID: msg.ID,
					UserID:   uid,
				})
			}
		}
	}
	return out, nil
}

// XAckSignupRiskEval acquitte les messages traités sur le Redis Stream NL-6.
func XAckSignupRiskEval(ctx context.Context, streamIDs ...string) error {
	if len(streamIDs) == 0 {
		return nil
	}
	client := redisgo.CoreClient()
	if client == nil {
		return nil
	}
	return client.XAck(ctx, variables.SignupRiskStreamKey, variables.SignupRiskStreamGroup, streamIDs...).Err()
}

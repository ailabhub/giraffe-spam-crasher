package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ailabhub/giraffe-spam-crasher/internal/consts"
	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
	"github.com/avast/retry-go"
	"github.com/redis/go-redis/v9"
)

type SpamProcessor struct {
	claudeProvider AIProvider
	redis          *redis.Client
}

func NewSpamProcessor(
	claudeProvider AIProvider,
	redis *redis.Client,
) *SpamProcessor {
	return &SpamProcessor{
		claudeProvider: claudeProvider,
		redis:          redis,
	}
}

func (s *SpamProcessor) CheckForSpam(ctx context.Context, message *structs.Message, useCache bool) (structs.SpamCheckResult, error) {
	var (
		spamScore structs.SpamCheckResult
		err       error
	)
	if useCache && message.Hash() != "" {
		spamScore, err = s.getFromCache(ctx, message)
		if err != nil {
			slog.Error("get from cache", "error", err)
		}
	}

	if spamScore.FromCache {
		return spamScore, nil
	}

	err = retry.Do(
		func() error {
			spamScore, err = s.getSpamScoreForMessage(ctx, message)
			if err != nil {
				if errors.Is(err, ErrInvalidClassificationFormat) {
					return retry.Unrecoverable(fmt.Errorf("s.SpamScoring.GetSpamScoreForMessage: %w", err))
				}
				return fmt.Errorf("s.SpamScoring.GetSpamScoreForMessage: %w", err)
			}

			return nil
		},
		retry.OnRetry(func(i uint, err error) {
			slog.Warn("Spam check failed, retrying", "attempt", i, "error", err)
		}),
		retry.Attempts(20),
		retry.Delay(100*time.Millisecond),
		retry.DelayType(retry.BackOffDelay),
	)
	if err != nil {
		return structs.SpamCheckResult{}, fmt.Errorf("retry.Do: %w", err)
	}

	if spamScore.ValueScore == nil {
		slog.Warn("Value score unavailable", "channelID", message.ChannelID, "messageID", message.MessageID)
		return spamScore, nil
	}

	cachedData, err := json.Marshal(spamScore)
	if err != nil {
		return structs.SpamCheckResult{}, fmt.Errorf("json.Marshal: %w", err)
	}

	if message.Hash() != "" {
		cacheKey := consts.RedisSpamCacheKey + message.Hash()
		s.redis.Set(ctx, cacheKey, cachedData, consts.SpamCacheTTL)
	}

	return spamScore, nil
}

func (s *SpamProcessor) getFromCache(ctx context.Context, message *structs.Message) (structs.SpamCheckResult, error) {
	cacheKey := consts.RedisSpamCacheKey + message.Hash()
	cachedResult, err := s.redis.Get(ctx, cacheKey).Result()
	if errors.Is(err, redis.Nil) {
		return structs.SpamCheckResult{}, nil
	}
	if err != nil {
		return structs.SpamCheckResult{}, fmt.Errorf("redis.Get: %w", err)
	}

	result, err := parseSpamClassification(cachedResult)
	if err != nil {
		return structs.SpamCheckResult{}, fmt.Errorf("parse cached classification: %w", err)
	}
	// Re-score legacy cache entries once. An explicit zero is a valid cache hit.
	result.FromCache = result.ValueScore != nil
	return result, nil
}

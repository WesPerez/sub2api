package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

// OpenAISessionExclusionCache keeps accounts rejected by an explicit session
// binding conflict out of that same group/session/model. First-output timeouts
// do not write this cache or affect later requests. Optional like other
// specialized GatewayCache capabilities.
type OpenAISessionExclusionCache interface {
	RecordOpenAISessionAccountExclusion(context.Context, int64, string, string, int64, time.Duration) error
	GetOpenAISessionAccountExclusions(context.Context, int64, string, string) ([]int64, error)
}

var ErrOpenAISessionExclusionCapacity = errors.New("session binding exclusions exhausted available capacity")

func openAISessionExclusionSelectionError(err error, hadExclusions bool) error {
	if hadExclusions && (errors.Is(err, ErrNoAvailableAccounts) || errors.Is(err, ErrNoAvailableCompactAccounts)) {
		return fmt.Errorf("%w: %w", ErrOpenAISessionExclusionCapacity, err)
	}
	return err
}

func (s *OpenAIGatewayService) withOpenAISessionAccountExclusions(ctx context.Context, groupID *int64, sessionHash, model string, excluded map[int64]struct{}) map[int64]struct{} {
	if s == nil || strings.TrimSpace(sessionHash) == "" || strings.TrimSpace(model) == "" {
		return excluded
	}
	cache, ok := s.cache.(OpenAISessionExclusionCache)
	if !ok {
		return excluded
	}
	readCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	ids, err := cache.GetOpenAISessionAccountExclusions(readCtx, derefGroupID(groupID), sessionHash, model)
	if err != nil {
		// Redis availability must not prevent an otherwise valid request.
		logger.L().Debug("openai.session_exclusion_read_failed", zap.Error(err))
		return excluded
	}
	if len(ids) == 0 {
		return excluded
	}
	merged := make(map[int64]struct{}, len(excluded)+len(ids))
	for id := range excluded {
		merged[id] = struct{}{}
	}
	for _, id := range ids {
		if id > 0 {
			merged[id] = struct{}{}
		}
	}
	return merged
}

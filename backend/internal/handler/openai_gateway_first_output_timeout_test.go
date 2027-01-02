package handler

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestOpenAIForwardMayFailoverOnlyAfterNonSemanticWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	before := service.OpenAICompactKeepaliveAdjustedWrittenSize(c)

	_, err := fmt.Fprint(c.Writer, ":\n\n")
	require.NoError(t, err)
	c.Writer.Flush()

	require.True(t, openAIForwardMayFailover(c, before, &service.UpstreamFailoverError{
		SafeToFailoverAfterWrite: true,
	}))
	require.False(t, openAIForwardMayFailover(c, before, &service.UpstreamFailoverError{}))
}

func TestOpenAIFirstOutputFailoverStopsAfterOneAccountSwitch(t *testing.T) {
	failoverErr := &service.UpstreamFailoverError{SafeToFailoverAfterWrite: true}
	count := 0

	require.False(t, openAIFirstOutputFailoverExhausted(nil, failoverErr, &count))
	require.Equal(t, 1, count)
	require.True(t, openAIFirstOutputFailoverExhausted(nil, failoverErr, &count))
	require.Equal(t, 1, count)
}

func TestOpenAIRequestAllowsFailoverReplayStopsCanceledClient(t *testing.T) {
	require.False(t, openAIRequestAllowsFailoverReplay(nil))

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	requestCtx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil).WithContext(requestCtx)

	require.True(t, openAIRequestAllowsFailoverReplay(c))
	cancel()
	require.False(t, openAIRequestAllowsFailoverReplay(c))
}

func TestRouterAdmissionDeadlineDoesNotCertifyRetry(t *testing.T) {
	for _, tc := range []struct {
		name                string
		canceled, committed bool
		wantCode            int
	}{
		{"expired", false, false, 504},
		{"client gone", true, false, 499},
		{"committed", false, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newHelperTestContext("POST", "/v1/responses")
			ctx, cancel := context.WithCancel(service.WithRouterSlotDeadline(c.Request.Context(), time.Now().Add(-time.Second), false))
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			if tc.canceled {
				cancel()
			}
			if tc.committed {
				c.Writer.WriteHeaderNow()
			}
			require.True(t, routerSlotExpired(c, zap.NewNop()))
			require.Equal(t, tc.wantCode, c.Writer.Status())
			for _, header := range []string{"X-Sub2-Retry-Safe", "X-Sub2-Error-Code", "X-Sub2-Failure-Scope"} {
				require.Empty(t, rec.Header().Get(header))
			}
			if tc.wantCode == 504 {
				require.Contains(t, rec.Body.String(), "admission_timeout")
			} else {
				require.Empty(t, rec.Body.String())
			}
		})
	}
}

func TestRouterAdmissionReceiptRequiresNegotiationAndNoForward(t *testing.T) {
	for _, forwarded := range []bool{false, true} {
		c, rec := newHelperTestContext("POST", "/v1/responses")
		route := firstOutputRoute{key: 1, stage: '1', receipt: true}
		end := time.Now().Add(3 * time.Second)
		route.startAdmission(c, end, false)
		require.Equal(t, end.Add(-150*time.Millisecond), routerAdmissionEnd(c))
		require.Equal(t, end, service.RouterSlotDeadline(c.Request.Context()))
		c.Set(admissionCutoffKey, time.Now().Add(-time.Second))
		if forwarded {
			var hints firstOutputHints
			first, _ := hints.bind(c, c.Request.Context(), route, &service.Account{ID: 1}, end)
			first.stopWatch()
			close(first.done)
			require.False(t, routerSlotExpired(c, zap.NewNop()))
			require.Empty(t, rec.Header().Get("X-Sub2-Error-Code"))
			continue
		}
		require.True(t, routerSlotExpired(c, zap.NewNop()))
		require.Equal(t, 504, rec.Code)
		require.Equal(t, "request", rec.Header().Get("X-Sub2-Failure-Scope"))
		require.Equal(t, "false", rec.Header().Get("X-Sub2-Semantic-Started"))
		require.Equal(t, "admission_timeout", rec.Header().Get("X-Sub2-Error-Code"))
		require.Empty(t, rec.Header().Get("X-Sub2-Retry-Safe"))
	}
}

func TestRouterForwardTimeoutPreservesRetryAndScope(t *testing.T) {
	for _, tc := range []struct {
		negotiated bool
		scope      service.GatewayFailureScope
		want       string
	}{
		{true, service.GatewayFailureScopeRequest, "request"},
		{false, service.GatewayFailureScopeRequest, "account"},
		{true, service.GatewayFailureScopeAccount, "account"},
	} {
		c, rec := newHelperTestContext("POST", "/v1/responses")
		route := firstOutputRoute{receipt: tc.negotiated, stage: '2'}
		route.startAdmission(c, time.Now().Add(time.Second), true)
		failure := &service.UpstreamFailoverError{StatusCode: 504, Reason: service.FirstOutputTimeoutReason, Scope: tc.scope}
		first := &firstOutputHint{}
		first.markRouterTimeout(c, failure, true, false)
		require.Equal(t, tc.want, rec.Header().Get("X-Sub2-Failure-Scope"))
		require.Equal(t, "true", rec.Header().Get("X-Sub2-Retry-Safe"))
	}
}

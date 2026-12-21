package service

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const messagesFirstContentDeadlineKey = "gateway.messages.first_content_deadline"

// Use the client's timeout only to shorten waits. Keep a margin to send
// the final error, and never attach a deadline to an established stream.
func SetMessagesFirstContentDeadline(c *gin.Context, started time.Time) {
	raw := strings.TrimSpace(c.GetHeader("X-Stainless-Timeout"))
	if raw == "" || strings.Trim(raw, "0123456789.") != "" {
		return
	}
	timeout, err := time.ParseDuration(raw + "s")
	if err != nil || timeout <= 0 {
		return
	}
	c.Set(messagesFirstContentDeadlineKey, started.Add(timeout-min(timeout/10, 5*time.Second)))
}

// SetResponsesFirstContentDeadline shares one budget across scheduling, headers
// and all Messages attempts. Clients can ask for a shorter timeout.
func SetResponsesFirstContentDeadline(c *gin.Context, started time.Time) {
	SetMessagesFirstContentDeadline(c, started)
	end := started.Add(defaultStreamFirstContentTimeout)
	if client := c.GetTime(messagesFirstContentDeadlineKey); client.IsZero() || client.After(end) {
		c.Set(messagesFirstContentDeadlineKey, end)
	}
}

func messagesContentWait(c *gin.Context, limit time.Duration) time.Duration {
	if c != nil {
		if end := c.GetTime(messagesFirstContentDeadlineKey); !end.IsZero() {
			return min(limit, time.Until(end))
		}
	}
	return limit
}

func messagesBudgetExpired(c *gin.Context) bool {
	return messagesContentWait(c, time.Second) <= 0
}

func messagesTimeout() *UpstreamFailoverError {
	return &UpstreamFailoverError{
		StatusCode:        http.StatusGatewayTimeout,
		Stage:             GatewayFailureStageInference,
		Reason:            "messages_first_content_deadline",
		NextAccountAction: NextAccountStop,
		ResponseBody:      []byte(`{"type":"error","error":{"type":"api_error","message":"Timed out waiting for upstream content"}}`),
	}
}

// After the headers arrive, the SSE reader takes over the remaining budget.
// Cancel on return from Forward, not when Do returns: the body is still live.
func messagesHeaderWatch(ctx context.Context, c *gin.Context) (context.Context, func() bool, context.CancelFunc) {
	if c == nil || c.GetTime(messagesFirstContentDeadlineKey).IsZero() {
		return ctx, func() bool { return true }, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(time.Until(c.GetTime(messagesFirstContentDeadlineKey)), cancel)
	return ctx, timer.Stop, func() {
		timer.Stop()
		cancel()
	}
}

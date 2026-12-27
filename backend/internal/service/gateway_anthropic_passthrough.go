package service

// 本文件由 gateway_service.go 纯移动拆分而来：Anthropic APIKey 直通
// （passthrough）转发路径及其流式/非流式响应与 usage 解析。仅做代码搬迁，
// 无任何行为变更。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/gin-gonic/gin"
)

type anthropicPassthroughForwardInput struct {
	Body          []byte
	Parsed        *ParsedRequest
	RequestModel  string
	OriginalModel string
	RequestStream bool
	StartTime     time.Time
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	reqModel string,
	originalModel string,
	reqStream bool,
	startTime time.Time,
) (*ForwardResult, error) {
	return s.forwardAnthropicAPIKeyPassthroughWithInput(ctx, c, account, anthropicPassthroughForwardInput{
		Body:          body,
		RequestModel:  reqModel,
		OriginalModel: originalModel,
		RequestStream: reqStream,
		StartTime:     startTime,
	})
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthroughWithInput(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	input anthropicPassthroughForwardInput,
) (*ForwardResult, error) {
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenType != "apikey" {
		return nil, fmt.Errorf("anthropic api key passthrough requires apikey token, got: %s", tokenType)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	logger.LegacyPrintf("service.gateway", "[Anthropic 自动透传] 命中 API Key 透传分支: account=%d name=%s model=%s stream=%v",
		account.ID, account.Name, input.RequestModel, input.RequestStream)

	if c != nil {
		c.Set("anthropic_passthrough", true)
	}
	// Pre-filter: strip empty text blocks (including nested in tool_result) to prevent upstream 400.
	input.Body = StripEmptyTextBlocks(input.Body)
	// Pre-filter: strip web-search history blocks the upstream cannot accept
	// (emulation-synthesized ones always; genuine ones additionally for
	// passback-required third-party upstreams such as GLM/Kimi/DeepSeek,
	// which reject server_tool_use with 400). input.RequestModel 已是映射后的模型 ID。
	input.Body = FilterWebSearchHistoryBlocks(input.Body, input.RequestModel)
	if input.Parsed != nil {
		// 透传分支也会改写实际 wire body，成功 usage hash 依赖这里同步当前 body。
		if err := input.Parsed.ReplaceBody(input.Body); err != nil {
			return nil, err
		}
	}

	var resp *http.Response
	retryStart := time.Now()
	retriedPrunedTools := false
	retriedThoughtSigRepair := false
	prunedToolsTruncated := 0
	if !ShouldPreFilterThinkingBlocks(input.RequestModel) {
		if stripped, ok := stripGeminiVertexThinkingSignatureMarker(input.Body); ok {
			input.Body = stripped
		}
	}
	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, input.RequestStream)
		upstreamReq, wireBody, err := s.buildUpstreamRequestAnthropicAPIKeyPassthrough(upstreamCtx, c, account, input.Body, token)
		releaseUpstreamCtx()
		if err != nil {
			return nil, err
		}
		if input.Parsed != nil && !bytes.Equal(wireBody, input.Body) {
			// build 阶段会按 beta 能力清理 body，发送前同步到 ParsedRequest 当前视图。
			if err := input.Parsed.ReplaceBody(wireBody); err != nil {
				return nil, err
			}
			input.Body = input.Parsed.Body.Bytes()
		}

		resp, err = s.httpUpstream.DoWithTLS(upstreamReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			// 传输层失败与账号可用性无关，交给公共处理函数包成 UpstreamFailoverError
			// 让 handler 换号；同时不写响应。详见 gateway_forward.go 同类分支注释。
			return nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
				UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
				Passthrough: true,
			}, transportFailoverSpec{
				Reason:       GatewayFailureReason("anthropic_passthrough_transport"),
				ResponseBody: anthropicTransportFailoverBody,
			})
		}

		// Anthropic safeguards and the provider WAF can report a request-level
		// refusal with statuses that are otherwise treated as ordinary client
		// errors (400/405). Classify only the known refusal fingerprints here so
		// the current request can try another account without changing account
		// health state or broadly retrying every 400.
		if isAnthropicSafetyRefusalStatus(resp.StatusCode) {
			respBody, readErr := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			if readErr == nil && isAnthropicSafetyRefusalResponse(resp.StatusCode, respBody) {
				return nil, s.newAnthropicSafetyFailoverError(c, resp, account, respBody)
			}
		}

		if resp.StatusCode == http.StatusBadRequest {
			respBody, readErr := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			if readErr == nil {
				if isMissingThoughtSignatureError(respBody) {
					if !retriedThoughtSigRepair && attempt < maxRetryAttempts {
						if repaired, repairedCount, changed := repairClaudeUnsignedToolUseThoughtSignatures(input.Body); changed {
							retriedThoughtSigRepair = true
							input.Body = repaired
							slog.Warn("gateway_passthrough_repaired_thought_signatures_on_400",
								"account_id", account.ID,
								"platform", account.Platform,
								"repaired_count", repairedCount,
							)
							continue
						}
					}
					appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
						ProxyID:            opsUpstreamProxyID(account),
						ProxyName:          opsUpstreamProxyName(account),
						Platform:           account.Platform,
						AccountID:          account.ID,
						AccountName:        account.Name,
						UpstreamStatusCode: resp.StatusCode,
						UpstreamRequestID:  resp.Header.Get("x-request-id"),
						UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
						Passthrough:        true,
						Kind:               "compat_thought_signature_failover",
						Message:            sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody))),
						Detail: func() string {
							if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
								return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
							}
							return ""
						}(),
					})
					logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Account %d(%s) platform=%s returned missing thought_signature 400; failing over without penalizing account",
						account.ID, account.Name, account.Platform)
					return nil, &UpstreamFailoverError{
						StatusCode:            http.StatusBadRequest,
						ResponseBody:          respBody,
						Stage:                 GatewayFailureStageRequestCompatibility,
						Reason:                GatewayFailureReason("missing_thought_signature"),
						RebindStickyOnSuccess: true,
					}
				}
				if isTooManyFunctionDeclarationsError(respBody) && !retriedPrunedTools && attempt < maxRetryAttempts {
					if pruned, truncated, changed := pruneClaudeRequestBodyTools(input.Body, MaxGeminiFunctionDeclarations); changed {
						retriedPrunedTools = true
						prunedToolsTruncated = truncated
						input.Body = pruned
						slog.Warn("gateway_passthrough_pruned_claude_tools_on_400",
							"account_id", account.ID,
							"platform", account.Platform,
							"truncated", truncated,
							"max_decls", MaxGeminiFunctionDeclarations,
						)
						continue
					}
				}
			}
		}

		// 透传分支禁止 400 请求体降级重试（该重试会改写请求体）
		if resp.StatusCode >= 400 && resp.StatusCode != 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
			if attempt < maxRetryAttempts {
				elapsed := time.Since(retryStart)
				if elapsed >= maxRetryElapsed {
					break
				}

				delay := retryBackoffDelay(attempt)
				remaining := maxRetryElapsed - elapsed
				if delay > remaining {
					delay = remaining
				}
				if delay <= 0 {
					break
				}

				respBody, _ := s.readUpstreamErrorBody(resp)
				_ = resp.Body.Close()
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
					Passthrough:        true,
					Kind:               "retry",
					Message:            extractUpstreamErrorMessage(respBody),
					Detail: func() string {
						if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
							return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
						}
						return ""
					}(),
				})
				logger.LegacyPrintf("service.gateway", "Anthropic passthrough account %d: upstream error %d, retry %d/%d after %v (elapsed=%v/%v)",
					account.ID, resp.StatusCode, attempt, maxRetryAttempts, delay, elapsed, maxRetryElapsed)
				if err := sleepWithContext(ctx, delay); err != nil {
					return nil, err
				}
				continue
			}
			break
		}

		break
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("upstream request failed: empty response")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
		if s.shouldFailoverUpstreamError(resp.StatusCode) {
			respBody, _ := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))

			logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Upstream error (retry exhausted, failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
				account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

			s.handleRetryExhaustedSideEffects(ctx, resp, account, input.RequestModel)
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				Passthrough:        true,
				Kind:               "retry_exhausted_failover",
				Message:            extractUpstreamErrorMessage(respBody),
				Detail: func() string {
					if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
						return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
					}
					return ""
				}(),
			})
			return nil, &UpstreamFailoverError{
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
			}
		}
		return s.handleRetryExhaustedError(ctx, resp, c, account, input.RequestModel)
	}

	if resp.StatusCode >= 400 && s.shouldFailoverUpstreamError(resp.StatusCode) {
		respBody, _ := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(respBody))

		logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Upstream error (failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
			account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

		s.handleFailoverSideEffects(ctx, resp, account, input.RequestModel)
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Passthrough:        true,
			Kind:               "failover",
			Message:            extractUpstreamErrorMessage(respBody),
			Detail: func() string {
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
				}
				return ""
			}(),
		})
		return nil, &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           respBody,
			RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
		}
	}

	if resp.StatusCode >= 400 {
		return s.handleErrorResponse(ctx, resp, c, account, input.RequestModel)
	}
	if (retriedPrunedTools || retriedThoughtSigRepair) && input.Parsed != nil {
		if err := input.Parsed.ReplaceBody(input.Body); err != nil {
			return nil, err
		}
	}
	if prunedToolsTruncated > 0 && c != nil {
		c.Header("X-Sub2api-Tools-Truncated", strconv.Itoa(prunedToolsTruncated))
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	var clientDisconnect bool
	if input.RequestStream {
		streamResult, err := s.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account, input.StartTime, input.RequestModel)
		if err != nil {
			// 流中断时保留已观测到的 usage 与错误一起返回，避免上游已计量的请求
			// 完全漏记漏计费（issue #5148）。
			if partial := partialStreamUsageResult(c, resp, streamResult, input.OriginalModel, input.RequestModel, input.StartTime, err); partial != nil {
				return partial, err
			}
			return nil, err
		}
		usage = streamResult.usage
		firstTokenMs = streamResult.firstTokenMs
		clientDisconnect = streamResult.clientDisconnect
	} else {
		usage, err = s.handleNonStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account)
		if err != nil {
			return nil, err
		}
	}
	if usage == nil {
		usage = &ClaudeUsage{}
	}

	return &ForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         *usage,
		Model:                         input.OriginalModel,
		UpstreamModel:                 input.RequestModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        input.RequestStream,
		Duration:                      time.Since(input.StartTime),
		FirstTokenMs:                  firstTokenMs,
		ClientDisconnect:              clientDisconnect,
	}, nil
}

func (s *GatewayService) buildUpstreamRequestAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
) (*http.Request, []byte, error) {
	body = stripDeferredToolCacheControl(body)
	// 与 buildUpstreamRequest 同源的 base 协议化：CN/多协议账号按协议 base 拼
	// /v1/messages（无 ?beta=true）；classic anthropic 保持
	// GetBaseURL()+"/v1/messages?beta=true"。认证 / clamp 与本次实际选用的 base 同源。
	targetURL := claudeAPIURL
	baseURL := getAnthropicGatewayBaseURL(account)
	if account.Type == AccountTypeAPIKey {
		protocolTargetURL, err := s.anthropicUpstreamTargetURL(account, "/v1/messages")
		if err != nil {
			return nil, nil, err
		}
		if protocolTargetURL != "" {
			targetURL = protocolTargetURL
		} else if account.Platform != PlatformAnthropic {
			return nil, nil, fmt.Errorf("account %d (%s) has no anthropic base url and cannot default to api.anthropic.com", account.ID, account.Platform)
		}
	}

	// 能力维度 body sanitize：透传路径上 anthropic-beta header 原样透传客户端值，
	// 依此决定是否保留 body 中的 context_management。避免“客户端 body 带字段但
	// header 忘记带 beta token”的客户端 bug 在透传场景下让上游 400。
	clientBeta := ""
	if c != nil && c.Request != nil {
		clientBeta = getHeaderRaw(c.Request.Header, "anthropic-beta")
	}
	// 账号覆写了 anthropic-beta 时，覆写值即最终上游值：净化以覆写值为准
	if beta, ok := account.HeaderOverrideValue("anthropic-beta"); ok {
		clientBeta = beta
	}
	if sanitized, changed := sanitizeAnthropicBodyForBetaTokens(body, clientBeta); changed {
		body = sanitized
	}

	// Ollama Cloud DeepSeek 出站 max_tokens clamp：判定与上方 targetURL 的
	// base 取值同源，详见 helper 注释。
	body = clampOllamaCloudAnthropicMessagesMaxTokens(account, baseURL, body)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}

	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			if !allowedHeaders[lowerKey] {
				continue
			}
			wireKey := resolveWireCasing(key)
			for _, v := range values {
				addHeaderRaw(req.Header, wireKey, v)
			}
		}
	}

	// 覆盖入站鉴权残留，并注入上游认证
	req.Header.Del("authorization")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	req.Header.Del("cookie")
	// Ollama Cloud Anthropic 兼容端点按实际 base_url 强制 Bearer（同上方
	// targetURL 的 base 取值），其余保持 extra/default 行为。
	setAnthropicAPIKeyAuthHeader(req.Header, account, token, baseURL)

	if getHeaderRaw(req.Header, "content-type") == "" {
		setHeaderRaw(req.Header, "content-type", "application/json")
	}
	if getHeaderRaw(req.Header, "anthropic-version") == "" {
		setHeaderRaw(req.Header, "anthropic-version", "2023-06-01")
	}

	// 账号级请求头覆写（最终生效，覆盖上面所有来源的同名头）
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	filterSonnet55ToolsetBetaHeader(req.Header, body, gjson.GetBytes(body, "model").String())

	return req, body, nil
}

func (s *GatewayService) handleStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	startTime time.Time,
	model string,
) (*streamingResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	w := c.Writer
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	writerSizeBeforeStream := w.Size()
	headersWritten := false
	streamCommitted := false
	commitHeaders := func() {
		if headersWritten {
			return
		}
		headersWritten = true
		writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)

		contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
		if contentType == "" {
			contentType = "text/event-stream"
		}
		c.Header("Content-Type", contentType)
		if c.Writer.Header().Get("Cache-Control") == "" {
			c.Header("Cache-Control", "no-cache")
		}
		if c.Writer.Header().Get("Connection") == "" {
			c.Header("Connection", "keep-alive")
		}
		c.Header("X-Accel-Buffering", "no")
		if v := resp.Header.Get("x-request-id"); v != "" {
			c.Header("x-request-id", v)
		}
	}
	isClientUncommitted := func() bool {
		return !streamCommitted && w.Size() == writerSizeBeforeStream
	}

	usage := &ClaudeUsage{}
	var firstTokenMs *int
	clientDisconnected := false
	sawTerminalEvent := false
	sawInBandError := false
	sawNonPingData := false

	writeLineToClient := func(rawLine string) {
		if clientDisconnected {
			return
		}
		commitHeaders()
		streamCommitted = true
		restored := reverseToolNamesIfPresentString(c, rawLine)
		if _, err := io.WriteString(w, restored); err != nil {
			clientDisconnected = true
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
			return
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			clientDisconnected = true
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
		}
	}

	scanner := bufio.NewScanner(resp.Body)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))

	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
		if !queueBudget.acquire(len(ev.line), done) {
			return false
		}
		select {
		case events <- ev:
			return true
		case <-done:
			queueBudget.release(len(ev.line))
			return false
		}
	}
	var lastReadAt int64
	atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
	go func(scanBuf *sseScannerBuf64K) {
		defer putSSEScannerBuf64K(scanBuf)
		defer close(events)
		for scanner.Scan() {
			atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
			if !sendEvent(scanEvent{line: scanner.Text()}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}(scanBuf)
	defer close(done)

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	var intervalTicker *time.Ticker
	if streamInterval > 0 {
		intervalTicker = time.NewTicker(streamInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}

	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}
	var keepaliveTimer *time.Timer
	if keepaliveInterval > 0 {
		keepaliveTimer = time.NewTimer(keepaliveInterval)
		defer keepaliveTimer.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTimer != nil {
		keepaliveCh = keepaliveTimer.C
	}
	lastDataAt := time.Now()
	resetKeepaliveTimer := func() {
		if keepaliveTimer == nil {
			return
		}
		if !keepaliveTimer.Stop() {
			select {
			case <-keepaliveTimer.C:
			default:
			}
		}
		keepaliveTimer.Reset(keepaliveInterval)
	}
	inPartialEvent := false
	// 透传流是即写即刷，拒答帧到达时字节早已 flush、200 已钉死，本次请求切不了号。
	// 但仍必须留痕 + 罚账号，否则客户端紧接着的重试会被粘性送回同一个坏账号，
	// 表现为「一直报 safeguards 却从不主副切换」。只报一次，避免打乱阈值窗口。
	refusalReported := false
	clientModel := compositeClientModel(ctx, "")

	var pendingEventLines []string
	currentEventName := ""
	currentEventIsError := false
	currentEventHasErrorData := false
	currentEventErrorData := ""
	currentEventIsPing := false
	resetCurrentEvent := func() {
		pendingEventLines = pendingEventLines[:0]
		currentEventName = ""
		currentEventIsError = false
		currentEventHasErrorData = false
		currentEventErrorData = ""
		currentEventIsPing = false
		inPartialEvent = false
	}

	// finalizeInBandError 处理当前缓冲的带内 SSE 错误事件：
	//   - 无论响应是否已提交给客户端，均对账号执行错误策略（含池模式下的临时不可调度规则）；
	//   - 若响应尚未提交且语义状态码满足 failover 条件，返回 UpstreamFailoverError 供上层切号；
	//   - 否则将原始错误事件透传刷出给客户端并标记 ResponseCommitted，防止上层再补写通用 502 帧。
	finalizeInBandError := func(appendBlankLine bool) *UpstreamFailoverError {
		sawInBandError = true
		rawBody := []byte(strings.TrimSpace(currentEventErrorData))
		safeguardHit := MarkClaudeSafeguardError(c, claudeAccountPlatform(account), http.StatusOK, rawBody, usage)
		if !safeguardHit {
			semanticStatus := anthropicPassthroughStreamErrorStatus(rawBody)
			canFailover := s.shouldFailoverUpstreamError(semanticStatus)
			allowAccountPolicy := canFailover || semanticStatus == http.StatusPaymentRequired
			shouldDisable := s.applyAnthropicPassthroughStreamErrorSideEffects(ctx, c, account, semanticStatus, rawBody, model, allowAccountPolicy)

			if allowAccountPolicy {
				s.recordAnthropicPassthroughStreamErrorOps(c, account, resp, semanticStatus, rawBody)
			}

			if isClientUncommitted() && canFailover {
				return &UpstreamFailoverError{
					StatusCode:             semanticStatus,
					ResponseBody:           rawBody,
					RetryableOnSameAccount: !shouldDisable && account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(semanticStatus),
				}
			}
		} else if mark := GetOpsCyberPolicy(c); mark != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, mark.Message, truncateString(string(rawBody), 2048))
		}

		for _, pending := range pendingEventLines {
			writeLineToClient(pending)
		}
		if appendBlankLine && !clientDisconnected {
			writeLineToClient("")
			if !clientDisconnected {
				flusher.Flush()
				lastDataAt = time.Now()
				resetKeepaliveTimer()
			}
		}
		if c != nil && streamCommitted {
			MarkResponseCommitted(c)
		}
		return nil
	}

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				if currentEventIsError {
					if failoverErr := finalizeInBandError(false); failoverErr != nil {
						return nil, failoverErr
					}
					resetCurrentEvent()
				} else if len(pendingEventLines) > 0 && (!isClientUncommitted() || (!currentEventIsPing && !sseLinesOnlyComments(pendingEventLines))) {
					for _, pending := range pendingEventLines {
						writeLineToClient(pending)
					}
					resetCurrentEvent()
				}
				if !clientDisconnected && streamCommitted {
					// 兜底补刷，确保最后一个未以空行结尾的事件也能及时送达客户端。
					flusher.Flush()
				}
				if !sawTerminalEvent {
					if clientDisconnected && streamInterval > 0 {
						lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
						if time.Since(lastRead) >= streamInterval {
							return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after timeout")
						}
					}
					if !sawInBandError && !clientDisconnected && !sawNonPingData && !usage.hasObservedTokens() {
						emptyBody := []byte(anthropicEmptyStreamErrorJSON)
						shouldDisable := s.applyAnthropicPassthroughStreamTempUnsched(ctx, c, account, http.StatusBadGateway, emptyBody, model)
						s.recordAnthropicPassthroughStreamErrorOps(c, account, resp, http.StatusBadGateway, emptyBody)
						if isClientUncommitted() {
							return nil, &UpstreamFailoverError{
								StatusCode:             http.StatusBadGateway,
								ResponseBody:           emptyBody,
								RetryableOnSameAccount: !shouldDisable && account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(http.StatusBadGateway),
							}
						}
					}
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, fmt.Errorf("stream usage incomplete: missing terminal event")
				}
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, nil
			}
			if ev.err != nil {
				if sawTerminalEvent {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, nil
				}
				if clientDisconnected {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after disconnect: %w", ev.err)
				}
				if errors.Is(ev.err, context.Canceled) || errors.Is(ev.err, context.DeadlineExceeded) {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete: %w", ev.err)
				}
				if errors.Is(ev.err, bufio.ErrTooLong) {
					logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] SSE line too long: account=%d max_size=%d error=%v", account.ID, maxLineSize, ev.err)
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, ev.err
				}
				if currentEventIsError {
					if failoverErr := finalizeInBandError(false); failoverErr != nil {
						return nil, failoverErr
					}
					resetCurrentEvent()
					if !clientDisconnected && streamCommitted {
						flusher.Flush()
					}
				}
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, fmt.Errorf("stream read error: %w", ev.err)
			}

			line := ev.line
			if line == "" {
				if currentEventIsError {
					if failoverErr := finalizeInBandError(true); failoverErr != nil {
						return nil, failoverErr
					}
					resetCurrentEvent()
					continue
				}
				if isClientUncommitted() && (len(pendingEventLines) == 0 || currentEventIsPing || sseLinesOnlyComments(pendingEventLines)) {
					// 首条有效内容到达前的上游 ping / 注释 / 前导空行不提交响应头，保留切号窗口。
					resetCurrentEvent()
					continue
				}
				for _, pending := range pendingEventLines {
					writeLineToClient(pending)
				}
				resetCurrentEvent()
				if !clientDisconnected {
					writeLineToClient("")
					if !clientDisconnected {
						// 按 SSE 事件边界刷出，减少每行 flush 带来的 syscall 开销。
						flusher.Flush()
						lastDataAt = time.Now()
						resetKeepaliveTimer()
					}
				}
				continue
			}

			if data, ok := extractAnthropicSSEDataLine(line); ok {
				trimmed := strings.TrimSpace(data)
				dataType := ""
				if trimmed != "" && trimmed != "[DONE]" && strings.HasPrefix(trimmed, "{") {
					dataType = strings.TrimSpace(gjson.Get(trimmed, "type").String())
				}
				if currentEventIsError || strings.EqualFold(dataType, "error") {
					currentEventIsError = true
					currentEventHasErrorData = true
					currentEventIsPing = false
					if trimmed != "" && len(currentEventErrorData) < tempUnschedBodyMaxBytes {
						if currentEventErrorData == "" {
							currentEventErrorData = trimmed
						} else {
							currentEventErrorData += "\n" + trimmed
						}
					}
					pendingEventLines = append(pendingEventLines, line)
					inPartialEvent = true
					continue
				}
				isPingEvent := strings.EqualFold(dataType, "ping") || (dataType == "" && currentEventIsPing)
				if isClientUncommitted() && isPingEvent {
					currentEventIsPing = true
					pendingEventLines = append(pendingEventLines, line)
					inPartialEvent = true
					continue
				}

				if !isPingEvent {
					currentEventIsPing = false
					sawNonPingData = true
				}
				observer.ObserveAnthropic([]byte(trimmed))
				parseSSEUsagePassthrough(data, usage)
				if MarkClaudeRefusalPayload(c, claudeAccountPlatform(account), []byte(trimmed), usage) {
					UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
				}
				// 透传流是逐行即写即刷，拒答帧到达时前面的 message_start 早已 flush 出去，
				// 200 已经钉死在客户端上，本次请求切不了号。但仍必须留痕并罚账号，否则客户端
				// 紧接着的重试会被粘性原样送回同一个坏账号，表现为「一直报 safeguards 却从不
				// 主副切换」。实测拒答是账号特有的，所以罚号换号确实有效。
				if !refusalReported && trimmed != "" && trimmed != "[DONE]" &&
					isAnthropicSafetyRefusalResponse(http.StatusForbidden, []byte(trimmed)) {
					refusalReported = true
					s.reportSafetyRefusalWithoutFailover(ctx, c, resp, account, model, "refusal arrived after stream commit", []byte(trimmed))
				}
				if anthropicStreamEventIsTerminal("", trimmed) {
					sawTerminalEvent = true
				}
				if firstTokenMs == nil && !isPingEvent && trimmed != "" && trimmed != "[DONE]" {
					ms := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &ms
				}

				if clientModel != "" && dataType == "message_start" && gjson.Get(data, "message.model").Exists() {
					if rewritten, err := sjson.Set(data, "message.model", clientModel); err == nil {
						line = "data: " + rewritten
					}
				}

				for _, pending := range pendingEventLines {
					writeLineToClient(pending)
				}
				pendingEventLines = pendingEventLines[:0]
				writeLineToClient(line)
				inPartialEvent = true
				continue
			}

			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "event:") {
				currentEventName = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
				currentEventIsPing = strings.EqualFold(currentEventName, "ping")
				currentEventIsError = currentEventHasErrorData || strings.EqualFold(currentEventName, "error")
				if anthropicStreamEventIsTerminal(currentEventName, "") {
					sawTerminalEvent = true
				}
				pendingEventLines = append(pendingEventLines, line)
				inPartialEvent = true
				continue
			}

			if isClientUncommitted() || currentEventIsError || len(pendingEventLines) > 0 {
				pendingEventLines = append(pendingEventLines, line)
				inPartialEvent = true
				continue
			}

			writeLineToClient(line)
			inPartialEvent = true

		case <-intervalCh:
			lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
			if time.Since(lastRead) < streamInterval {
				continue
			}
			if clientDisconnected {
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after timeout")
			}
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Stream data interval timeout: account=%d model=%s interval=%s", account.ID, model, streamInterval)
			if s.rateLimitService != nil {
				s.rateLimitService.HandleStreamTimeout(ctx, account, model)
			}
			return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, fmt.Errorf("stream data interval timeout")

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			if inPartialEvent {
				resetKeepaliveTimer()
				continue
			}
			if time.Since(lastDataAt) < keepaliveInterval {
				resetKeepaliveTimer()
				continue
			}
			commitHeaders()
			streamCommitted = true
			if _, err := fmt.Fprint(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n"); err != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during keepalive ping, continue draining upstream for usage: account=%d", account.ID)
				continue
			}
			flusher.Flush()
			lastDataAt = time.Now()
			resetKeepaliveTimer()
		}
	}
}

const anthropicEmptyStreamErrorJSON = `{"type":"error","error":{"type":"upstream_error","message":"Upstream stream ended without a response"}}`

var anthropicStreamErrorStatusPaths = []string{
	"error.status_code",
	"error.status",
	"status_code",
	"status",
}

// anthropicPassthroughStreamErrorStatus 从 Anthropic 带内 SSE error JSON 提取语义 HTTP 状态码：
// 优先使用载荷显式携带的 4xx/5xx 状态码，否则按 error.type / error.code 归类，默认 502。
func anthropicPassthroughStreamErrorStatus(payload []byte) int {
	if len(payload) > 0 {
		for _, path := range anthropicStreamErrorStatusPaths {
			if status := int(gjson.GetBytes(payload, path).Int()); status >= 400 && status <= 599 {
				return status
			}
		}
		errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.type").String()))
		errCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.code").String()))
		switch errType {
		case "overloaded_error":
			return 529
		case "rate_limit_error":
			return http.StatusTooManyRequests
		case "authentication_error":
			return http.StatusUnauthorized
		case "permission_error":
			return http.StatusForbidden
		case "billing_error":
			return http.StatusPaymentRequired
		case "not_found_error":
			return http.StatusNotFound
		case "request_too_large":
			return http.StatusRequestEntityTooLarge
		case "invalid_request_error":
			return http.StatusBadRequest
		}
		switch errCode {
		case "gateway_concurrency_limit", "rate_limit_exceeded":
			return http.StatusTooManyRequests
		case "overloaded", "overloaded_error":
			return 529
		}
	}
	return http.StatusBadGateway
}

func sseLinesOnlyComments(lines []string) bool {
	if len(lines) == 0 {
		return false
	}
	for _, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), ":") {
			return false
		}
	}
	return true
}

func anthropicPassthroughAccountStateContext(ctx context.Context, c *gin.Context) (context.Context, context.CancelFunc) {
	baseCtx := ctx
	if baseCtx == nil && c != nil && c.Request != nil {
		baseCtx = c.Request.Context()
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(baseCtx), 5*time.Second)
}

// applyAnthropicPassthroughStreamErrorSideEffects 对带内 SSE 错误执行账号侧错误策略：
// 满足 failover 条件的状态码走 HandleUpstreamError（兼容池模式下的临时不可调度规则及模型级作用域），
// 其余状态码仅评估显式配置的临时不可调度规则。
func (s *GatewayService) applyAnthropicPassthroughStreamErrorSideEffects(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	statusCode int,
	payload []byte,
	model string,
	allowAccountPolicy bool,
) bool {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.accountRepo == nil || account == nil {
		return false
	}
	if !allowAccountPolicy {
		return s.applyAnthropicPassthroughStreamTempUnsched(ctx, c, account, statusCode, payload, model)
	}
	stateCtx, cancel := anthropicPassthroughAccountStateContext(ctx, c)
	defer cancel()
	// 传入空响应头，避免将外层 HTTP 200 的正常头当作错误限流头解析。
	return s.rateLimitService.HandleUpstreamError(stateCtx, account, statusCode, http.Header{}, payload, model)
}

// applyAnthropicPassthroughStreamTempUnsched 仅评估账号显式配置的临时不可调度规则，
// 遵循 ShouldHandleErrorCode 与 tempUnschedRulesApply 门控，不触发默认永久停用。
func (s *GatewayService) applyAnthropicPassthroughStreamTempUnsched(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	statusCode int,
	payload []byte,
	model string,
) bool {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.accountRepo == nil || account == nil || !account.IsTempUnschedulableEnabled() {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) || !tempUnschedRulesApply(account, statusCode, payload, model) {
		return false
	}
	stateCtx, cancel := anthropicPassthroughAccountStateContext(ctx, c)
	defer cancel()
	stateCtx = withTempUnschedulableModel(stateCtx, []string{model})
	return s.rateLimitService.tryTempUnschedulable(stateCtx, account, statusCode, payload, model)
}

func (s *GatewayService) recordAnthropicPassthroughStreamErrorOps(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	semanticStatus int,
	rawBody []byte,
) {
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(rawBody)))
	upstreamDetail := ""
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(rawBody), maxBytes)
	}
	reqID := ""
	if resp != nil {
		reqID = resp.Header.Get("x-request-id")
	}
	var accountID int64
	var accountName, platform string
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		platform = account.Platform
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           platform,
		AccountID:          accountID,
		AccountName:        accountName,
		UpstreamStatusCode: semanticStatus,
		UpstreamRequestID:  reqID,
		Passthrough:        true,
		Kind:               "stream_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	logger.LegacyPrintf("service.gateway",
		"[Anthropic passthrough] SSE error event in stream: Account=%d(%s) Status=%d RequestID=%s Body=%s",
		accountID, accountName, semanticStatus, reqID, truncateString(string(rawBody), 1000),
	)
}

func extractAnthropicSSEDataLine(line string) (string, bool) {
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	start := len("data:")
	for start < len(line) {
		if line[start] != ' ' && line[start] != '\t' {
			break
		}
		start++
	}
	return line[start:], true
}

// parseSSEUsagePassthrough 从 Anthropic SSE data 行提取 usage（包级函数：
// Anthropic 平台 passthrough 与国产供应商原生 Anthropic 直通共用）。
func parseSSEUsagePassthrough(data string, usage *ClaudeUsage) {
	if usage == nil || data == "" || data == "[DONE]" {
		return
	}

	parsed := gjson.Parse(data)
	switch parsed.Get("type").String() {
	case "message_start":
		msgUsage := parsed.Get("message.usage")
		if msgUsage.Exists() {
			usage.InputTokens = int(msgUsage.Get("input_tokens").Int())
			// 与通用解析一致：保留 message_start 已上报的输出用量，message_delta 的累计值随后覆盖。
			if v := msgUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}

			mergeRawAnthropicCacheCreationUsage(msgUsage, usage)
		}
	case "message_delta":
		deltaUsage := parsed.Get("usage")
		if deltaUsage.Exists() {
			if v := deltaUsage.Get("input_tokens").Int(); v > 0 {
				usage.InputTokens = int(v)
			}
			if v := deltaUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}
			mergeRawAnthropicCacheCreationUsage(deltaUsage, usage)
		}
	default:
		usageNode := parsed.Get("usage")
		if !usageNode.Exists() || usageNode.Type == gjson.Null {
			usageNode = parsed.Get("message.usage")
		}
		mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	}

	// Kimi's Anthropic-compatible stream uses input_tokens with two meanings:
	// message_start reports total prompt input, while message_delta reports only
	// uncached input. prompt_tokens remains the total in both events. Normalize
	// to ClaudeUsage's mutually-exclusive buckets so downstream billing does not
	// subtract cache tokens from an already-uncached value.
	usageNode := parsed.Get("usage")
	if parsed.Get("type").String() == "message_start" {
		usageNode = parsed.Get("message.usage")
	}
	if !usageNode.Exists() || usageNode.Type == gjson.Null {
		usageNode = parsed.Get("message.usage")
	}
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			if tokens := int(value.Int()); tokens > 0 {
				usage.CacheReadInputTokens = tokens
				break
			}
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
}

// normalizeAnthropicCompatiblePromptUsage converts provider-native OpenAI-style
// prompt/cache fields into Claude's mutually-exclusive usage buckets. Native
// Anthropic responses do not expose these aliases and are left alone.
func normalizeAnthropicCompatiblePromptUsage(usageNode gjson.Result, usage *ClaudeUsage) bool {
	if usage == nil || !usageNode.Exists() {
		return false
	}
	promptTokens := usageNode.Get("prompt_tokens")
	promptCacheHitTokens := usageNode.Get("prompt_cache_hit_tokens")
	promptCacheMissTokens := usageNode.Get("prompt_cache_miss_tokens")
	if (!promptTokens.Exists() || promptTokens.Int() <= 0) &&
		!promptCacheHitTokens.Exists() && !promptCacheMissTokens.Exists() && !usage.promptTotalPresent {
		return false
	}

	cacheReadTokens := usage.CacheReadInputTokens
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			cacheReadTokens = max(int(value.Int()), 0)
			if cacheReadTokens > 0 {
				break
			}
		}
	}

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if cacheReadTokens > 0 || usage.CacheReadInputTokens <= 0 {
		usage.CacheReadInputTokens = cacheReadTokens
	}
	var cacheMissTokens *int
	if promptCacheMissTokens.Exists() && promptCacheMissTokens.Type != gjson.Null {
		value := int(promptCacheMissTokens.Int())
		cacheMissTokens = &value
	}
	normalizeAnthropicPromptTotal(usage, int(promptTokens.Int()), cacheMissTokens)
	return true
}

func parseClaudeUsageFromResponseBody(body []byte) *ClaudeUsage {
	usage := &ClaudeUsage{}
	if len(body) == 0 {
		return usage
	}

	parsed := gjson.ParseBytes(body)
	usageNode := parsed.Get("usage")
	if !usageNode.Exists() {
		return usage
	}

	usage.InputTokens = int(usageNode.Get("input_tokens").Int())
	usage.OutputTokens = int(usageNode.Get("output_tokens").Int())
	usage.CacheReadInputTokens = int(usageNode.Get("cache_read_input_tokens").Int())

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if usage.CacheReadInputTokens == 0 {
		if cached := usageNode.Get("cached_tokens").Int(); cached > 0 {
			usage.CacheReadInputTokens = int(cached)
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
	return usage
}

// invalidNonStreamingJSONFailoverError 把"上游 2xx 返回非 JSON body"归一为
// failover 错误（包级函数：Anthropic 平台 passthrough 与国产供应商原生
// Anthropic 直通共用）。
func invalidNonStreamingJSONFailoverError(
	ctx context.Context,
	rateLimitService *RateLimitService,
	resp *http.Response,
	account *Account,
	body []byte,
	parseErr error,
	requestedModel ...string,
) error {
	const statusCode = http.StatusBadGateway

	accountID := int64(0)
	accountName := ""
	retryableOnSameAccount := false
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		retryableOnSameAccount = account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode)
	}

	logger.LegacyPrintf(
		"service.gateway",
		"Account %d(%s): upstream returned non-JSON 2xx response, attempting failover: status=%d request_id=%s error=%v",
		accountID,
		accountName,
		resp.StatusCode,
		resp.Header.Get("x-request-id"),
		parseErr,
	)

	if rateLimitService != nil && account != nil {
		if len(requestedModel) > 0 {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body, requestedModel[0])
		} else {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body)
		}
	}

	return &UpstreamFailoverError{
		StatusCode:             statusCode,
		ResponseBody:           body,
		ResponseHeaders:        resp.Header,
		RetryableOnSameAccount: retryableOnSameAccount,
	}
}

func (s *GatewayService) handleNonStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
) (*ClaudeUsage, error) {
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, anthropicTooLargeError)
	if err != nil {
		return nil, err
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveAnthropic(body)

	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		var raw json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, invalidNonStreamingJSONFailoverError(ctx, s.rateLimitService, resp, account, body, err)
		}
		// 200 响应体里的 stop_reason:refusal：此刻还没向客户端写任何字节，failover 窗口
		// 完好，必须切号。把拒答原样透传会让 Claude Code 触发 scope=session 的
		// model_refusal_fallback，整个会话被钉死降级，之后再也没机会落到副号。
		if isAnthropicSafetyRefusalResponse(resp.StatusCode, body) {
			return nil, s.newAnthropicSafetyFailoverError(c, resp, account, body)
		}
	}

	usage := parseClaudeUsageFromResponseBody(body)
	MarkClaudeRefusalPayload(c, claudeAccountPlatform(account), body, usage)
	if IsForceCacheBilling(ctx) && usage.InputTokens > 0 {
		body, err = classifyAnthropicResponseInputAsCacheRead(body, usage)
		if err != nil {
			return nil, err
		}
	}

	writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	contentType := normalizeJSONBodyContentType(c.Writer.Header(), resp.Header.Get("Content-Type"), body)
	body = restoreCompositeClientModel(ctx, body)
	body = reverseToolNamesIfPresent(c, body)
	c.Data(resp.StatusCode, contentType, body)
	return usage, nil
}

func classifyAnthropicResponseInputAsCacheRead(body []byte, usage *ClaudeUsage) ([]byte, error) {
	classified, err := sjson.SetBytes(body, "usage.input_tokens", 0)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing input tokens: %w", err)
	}
	classified, err = sjson.SetBytes(classified, "usage.cache_read_input_tokens", usage.CacheReadInputTokens+usage.InputTokens)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing cache read tokens: %w", err)
	}
	return classified, nil
}

func writeAnthropicPassthroughResponseHeaders(dst http.Header, src http.Header, filter *responseheaders.CompiledHeaderFilter) {
	if dst == nil || src == nil {
		return
	}
	if filter != nil {
		responseheaders.WriteFilteredHeaders(dst, src, filter)
		return
	}
	if v := strings.TrimSpace(src.Get("Content-Type")); v != "" {
		dst.Set("Content-Type", v)
	}
	if v := strings.TrimSpace(src.Get("x-request-id")); v != "" {
		dst.Set("x-request-id", v)
	}
}

func (s *GatewayService) newAnthropicSafetyFailoverError(c *gin.Context, resp *http.Response, account *Account, body []byte) *UpstreamFailoverError {
	statusCode := resp.StatusCode
	if statusCode == http.StatusOK {
		statusCode = http.StatusForbidden
	}
	message := strings.TrimSpace(extractUpstreamErrorMessage(body))
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: statusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "safety_refusal_failover",
		Message:            sanitizeUpstreamErrorMessage(message),
		Detail: func() string {
			if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
				return truncateString(string(body), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
			}
			return ""
		}(),
	})
	logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] safeguards refusal, failover account=%d(%s) status=%d request_id=%s body=%s",
		account.ID, account.Name, statusCode, resp.Header.Get("x-request-id"), truncateString(string(body), 1000))
	return &UpstreamFailoverError{
		StatusCode:      statusCode,
		ResponseBody:    append([]byte(nil), body...),
		ResponseHeaders: resp.Header.Clone(),
		Scope:           GatewayFailureScopeAccount,
		Reason:          GatewayFailureReason("anthropic_safeguards"),
	}
}

func isAnthropicSafetyRefusalStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusMethodNotAllowed:
		return true
	default:
		return false
	}
}

func isAnthropicSafetyRefusalResponse(statusCode int, body []byte) bool {
	if len(body) == 0 {
		return false
	}
	if hasAnthropicRefusalStopReason(body) {
		return true
	}
	if !isAnthropicSafetyRefusalStatus(statusCode) {
		return false
	}

	text := strings.ToLower(string(body))
	message := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	if message != "" {
		text += "\n" + message
	}

	if strings.Contains(text, "safeguards flagged this message") {
		return true
	}
	if strings.Contains(text, "real-time cyber safeguards") &&
		(strings.Contains(text, "usage policy") || strings.Contains(text, "refusal")) {
		return true
	}
	if strings.Contains(text, "violative cyber") && strings.Contains(text, "usage policy") {
		return true
	}
	if strings.Contains(text, "blocked as it may cause potential threats to the server's security") {
		return true
	}
	return strings.Contains(text, "访问被阻断") && strings.Contains(text, "安全威胁")
}

func hasAnthropicRefusalStopReason(body []byte) bool {
	parsed := gjson.ParseBytes(body)
	for _, path := range []string{"stop_reason", "message.stop_reason", "delta.stop_reason"} {
		if strings.EqualFold(strings.TrimSpace(parsed.Get(path).String()), "refusal") {
			return true
		}
	}
	return false
}

const anthropicUnfailedOverRefusalUpstreamMessage = "Anthropic upstream returned a safeguards refusal that could no longer be failed over"

// reportSafetyRefusalWithoutFailover 记录「安全拒答到达时已经切不了号」。
//
// 两个调用现场都是流式：透传流与非透传流都逐行即写即刷，refusal 帧到达时前面的
// message_start 早已 flush 出去、200 已钉死在客户端上，newAnthropicSafetyFailoverError
// 那条真切号的路走不了了，任何位置的 refusal 都只能事后归因。真能切号的只剩非流式路径
// （响应体全在手、一个字节都还没写），那条路直接走 newAnthropicSafetyFailoverError。
//
// 必须留痕的理由：不罚账号的话，客户端紧接着
// 的重试会被粘性原样送回同一个坏账号，表现为「一直报 safeguards 却从不主副切换」。实测拒答
// 是**账号特有**的（主号每帧被拒的同时，副号的同一请求成功），所以罚号换号确实有效。
// 沿用 stream_timeout_settings 的开关/阈值/窗口（运维只需一个旋钮），只在 keyword 与文案上
// 区分；线上阈值为 1 = 第一次拒答就把该账号冷却 1 分钟，下一发自然落到副号。
//
// 极端情形（提示词本身违规导致所有账号都拒）会让各账号各自冷却一个阈值窗口，代价可接受：
// 冷却是分钟级临时态，且客户端此时无论换到哪个号都拿不到有效响应。
func (s *GatewayService) reportSafetyRefusalWithoutFailover(ctx context.Context, c *gin.Context, resp *http.Response, account *Account, model, reason string, body []byte) {
	if account == nil {
		return
	}
	statusCode := http.StatusForbidden
	upstreamRequestID := ""
	if resp != nil {
		upstreamRequestID = resp.Header.Get("x-request-id")
		if resp.StatusCode != 0 && resp.StatusCode != http.StatusOK {
			statusCode = resp.StatusCode
		}
	}
	message := strings.TrimSpace(extractUpstreamErrorMessage(body))
	if message == "" {
		message = anthropicUnfailedOverRefusalUpstreamMessage
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: statusCode,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "safety_refusal_no_failover",
		Message:            sanitizeUpstreamErrorMessage(message),
		Detail:             reason,
	})
	logger.LegacyPrintf("service.gateway", "[Anthropic] safeguards refusal, too late to failover: account=%d(%s) model=%s request_id=%s reason=%s body=%s",
		account.ID, account.Name, model, upstreamRequestID, reason, truncateString(string(body), 1000))
	if s.rateLimitService != nil {
		s.rateLimitService.HandleStreamRefused(ctx, account, model)
	}
}

// normalizeJSONBodyContentType 修正上游对 JSON 响应体的错误 Content-Type 声明。
//
// 透传分支原样复制上游 Content-Type，但中转类上游（oneapi/自建 relay）常把
// /v1/messages 的 JSON 响应标成 text/plain，严格客户端会直接判定
// "API returned an empty or malformed response (HTTP 200)" 并丢弃整个响应——
// 哪怕响应体本身是完好的 Anthropic message。非透传分支早就默认 application/json
// （见 handleNonStreamingResponse），这里补齐同样的保证。
//
// 只在响应体确实是 JSON 且上游声明不是 JSON 媒体类型时改写：非 JSON 体（如上游
// 直接吐纯文本错误）保持原声明，不掩盖上游真实行为。dst 非空时必须一并覆盖，
// 因为 WriteFilteredHeaders 已把上游值写进 header map，而 gin 的 writeContentType
// 只在 header 缺失时才会写入。
func normalizeJSONBodyContentType(dst http.Header, upstreamContentType string, body []byte) string {
	contentType := strings.TrimSpace(upstreamContentType)
	// 上游已声明 JSON：原样保留（含 charset 等参数）。
	if isJSONMediaType(contentType) {
		return contentType
	}
	// 响应体不是 JSON：不掩盖上游的真实声明，仅在其缺失时兜底。
	if !bodyLooksLikeJSON(body) {
		if contentType == "" {
			return "application/json"
		}
		return contentType
	}
	if dst != nil {
		dst.Set("Content-Type", "application/json")
	}
	return "application/json"
}

// isJSONMediaType 判断媒体类型是否为 JSON 家族（含 application/*+json 与 text/json）。
func isJSONMediaType(contentType string) bool {
	mediaType := strings.ToLower(strings.TrimSpace(contentType))
	if idx := strings.IndexByte(mediaType, ';'); idx >= 0 {
		mediaType = strings.TrimSpace(mediaType[:idx])
	}
	return mediaType == "application/json" ||
		mediaType == "text/json" ||
		strings.HasSuffix(mediaType, "+json")
}

// bodyLooksLikeJSON 只做首字符判定 + json.Valid 校验，避免对大响应体反复反序列化。
func bodyLooksLikeJSON(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		return false
	}
	return json.Valid(trimmed)
}

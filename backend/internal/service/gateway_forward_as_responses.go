package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// resolveAnthropicResponsesModel returns the upstream model that a Responses
// request for requestedModel is sent to on this account.
func resolveAnthropicResponsesModel(account *Account, requestedModel string) (string, bool) {
	if account.IsBedrock() {
		return ResolveBedrockModelID(account, requestedModel)
	}
	mappedModel := requestedModel
	if account.Type == AccountTypeAPIKey || account.Type == AccountTypeServiceAccount {
		mappedModel = account.GetMappedModel(requestedModel)
	}
	if mappedModel == requestedModel && account.Platform == PlatformAnthropic && account.Type == AccountTypeServiceAccount {
		normalized := normalizeVertexAnthropicModelID(claude.NormalizeModelID(requestedModel))
		if normalized != requestedModel {
			mappedModel = normalized
		}
	} else if mappedModel == requestedModel && account.Platform == PlatformAnthropic && account.Type != AccountTypeAPIKey {
		normalized := claude.NormalizeModelID(requestedModel)
		if normalized != requestedModel {
			mappedModel = normalized
		}
	}
	return mappedModel, true
}

// ForwardAsResponses accepts an OpenAI Responses API request body, converts it
// to Anthropic Messages format, forwards to the Anthropic upstream, and converts
// the response back to Responses format. This enables OpenAI Responses API
// clients to access Anthropic models through Anthropic platform groups.
//
// The method follows the same pattern as OpenAIGatewayService.ForwardAsAnthropic
// but in reverse direction: Responses → Anthropic upstream → Responses.
func (s *GatewayService) ForwardAsResponses(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	parsed *ParsedRequest,
) (*ForwardResult, error) {
	return retryUpstream429(ctx, c, account, func(ctx context.Context) (*ForwardResult, error) {
		return s.forwardAsResponsesOnce(ctx, c, account, body, parsed)
	})
}

func (s *GatewayService) forwardAsResponsesOnce(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	parsed *ParsedRequest,
) (*ForwardResult, error) {
	startTime := time.Now()
	if messagesBudgetExpired(c) {
		return nil, messagesTimeout()
	}
	if err := rejectGeminiAccountOnAnthropicChain(account); err != nil {
		return nil, err
	}

	// Legacy messages need the final upstream model to decide which history to keep.
	ingressModel, _ := resolveAnthropicResponsesModel(account, gjson.GetBytes(body, "model").String())
	normalizedBody, normalized, err := normalizeOpenAIResponsesLegacyIngressForUpstream(s.cfg, body, ingressModel)
	if err != nil {
		return nil, err
	}
	if normalized {
		body = normalizedBody
	}

	resolvedBody, resolvedInputItems, shouldStore, prevID, err := resolveStatelessResponsesPreviousHistory(ctx, c, s.cache, &s.localResponsesState, body)
	if err != nil {
		if errors.Is(err, ErrGeminiResponsesStateNotFound) {
			msg := fmt.Sprintf("Previous response with id %q not found.", prevID)
			writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", msg)
			return nil, errors.New(msg)
		}
		if prevID != "" {
			writeResponsesError(c, http.StatusServiceUnavailable, "server_error", "Failed to load previous response state")
			return nil, err
		}
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	body = resolvedBody

	// 1. Lower Codex client-side tools to function tools understood by Anthropic.
	adaptedBody, clientToolMapping, err := adaptResponsesClientToolsForAnthropic(body)
	if err != nil {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", "Invalid Responses tools")
		return nil, fmt.Errorf("adapt responses client tools: %w", err)
	}
	if sanitizedBody, changed, sanitizeErr := sanitizeOpenAIResponsesToolSchemasForPlatform(adaptedBody, account.Platform); sanitizeErr == nil && changed {
		adaptedBody = sanitizedBody
	}

	// 2. Parse Responses request
	var responsesReq apicompat.ResponsesRequest
	if err := json.Unmarshal(adaptedBody, &responsesReq); err != nil {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", "Invalid Responses request")
		return nil, fmt.Errorf("parse responses request: %w", err)
	}
	if len(resolvedInputItems) == 0 {
		err := errors.New("input must be a string or array")
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	originalModel := responsesReq.Model
	clientStream := responsesReq.Stream

	// 3. Convert Responses → Anthropic
	// Resolve the final upstream model before model-specific conversion.
	mappedModel, ok := resolveAnthropicResponsesModel(account, originalModel)
	if !ok {
		err := fmt.Errorf("unsupported bedrock model: %s", originalModel)
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	if err := validateClaude55Request(body, mappedModel); err != nil {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	applyResponsesTurnEffort(&responsesReq, adaptedBody)
	responsesReq.Model = mappedModel
	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(&responsesReq)
	if err != nil {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, fmt.Errorf("convert responses to anthropic: %w", err)
	}

	// 4. Force upstream streaming (Anthropic works best with streaming)
	anthropicReq.Stream = true

	logger.L().Debug("gateway forward_as_responses: model mapping applied",
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("mapped_model", mappedModel),
		zap.Bool("client_stream", clientStream),
	)

	// 5. Marshal Anthropic request body
	anthropicBody, err := json.Marshal(anthropicReq)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}

	// 6. Apply Claude Code mimicry for OAuth accounts (non-Claude-Code endpoints).
	// OpenAI Responses 协议进来的请求永远不是 Claude Code 客户端，所以对 OAuth 账号
	// 必须完整执行 /v1/messages 主路径上的伪装链路（system 重写 + normalize + metadata 注入），
	// 否则会被 Anthropic 判为第三方应用并扣 extra usage。
	// 见 applyClaudeCodeOAuthMimicryToBody 的 godoc。
	isClaudeCode := false
	shouldMimicClaudeCode := account.IsOAuth() && !isClaudeCode

	if shouldMimicClaudeCode {
		anthropicBody = s.applyClaudeCodeOAuthMimicryToBody(ctx, c, account, anthropicBody, anthropicReq.System, mappedModel)
	}

	// 7. Enforce cache_control block limit
	anthropicBody = enforceCacheControlLimit(anthropicBody)

	// Long header waits and buffered thinking can outlive downstream idle
	// limits. Comments keep the connection alive without committing a response
	// item or preventing an account change.
	if clientStream && s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		stop := startOpenAISSEKeepalive(c, time.Duration(s.cfg.Gateway.StreamKeepaliveInterval)*time.Second)
		defer stop()
	}
	// Detach before arming the header deadline, including the signature retry.
	upstreamCtx, release := detachStreamUpstreamContext(ctx, true)
	defer release()
	upstreamCtx, stopWatch, cancel := messagesHeaderWatch(upstreamCtx, c)
	defer cancel()
	resp, forwardedBody, err := s.sendResponsesAsMessages(upstreamCtx, c, account, anthropicBody, originalModel, mappedModel, shouldMimicClaudeCode)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusBadRequest && account.Type == AccountTypeAPIKey && apicompat.IsGeminiMessagesModel(mappedModel) {
		raw, readErr := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		var retryBody []byte
		if readErr == nil && isTooManyFunctionDeclarationsError(raw) {
			if pruned, truncated, changed := pruneClaudeRequestBodyTools(anthropicBody, MaxGeminiFunctionDeclarations); changed {
				logger.L().Warn("forward_as_responses: pruned excess tool declarations on 400",
					zap.Int64("account_id", account.ID),
					zap.String("mapped_model", mappedModel),
					zap.Int("truncated", truncated),
					zap.Int("max_decls", MaxGeminiFunctionDeclarations),
				)
				retryBody = pruned
			}
		} else if readErr == nil && isMissingThoughtSignatureError(raw) {
			if anthropicReq.RecoverUnsignedToolHistory() {
				recovered, marshalErr := json.Marshal(anthropicReq)
				if marshalErr != nil {
					return nil, fmt.Errorf("marshal recovered Messages history: %w", marshalErr)
				}
				retryBody = enforceCacheControlLimit(recovered)
			} else if repaired, count, changed := repairClaudeUnsignedToolUseThoughtSignatures(anthropicBody); changed {
				logger.L().Warn("forward_as_responses: injected fallback thought_signature for unsigned tool_use blocks on 400",
					zap.Int64("account_id", account.ID),
					zap.String("mapped_model", mappedModel),
					zap.Int("repaired_blocks", count),
				)
				retryBody = enforceCacheControlLimit(repaired)
			}
		}
		if len(retryBody) > 0 {
			resp, forwardedBody, err = s.sendResponsesAsMessages(upstreamCtx, c, account, retryBody, originalModel, mappedModel, false)
			if err != nil {
				return nil, err
			}
		} else {
			resp.Body = io.NopCloser(bytes.NewReader(raw))
		}
	}
	defer func() { _ = resp.Body.Close() }()

	// Bill the final Anthropic effort after conversion and account normalization.
	reasoningEffort := NormalizeClaudeOutputEffort(gjson.GetBytes(forwardedBody, "output_config.effort").String())
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, forwardedBody, mappedModel)

	// Handle error response with failover
	if resp.StatusCode >= 400 {
		respBody, _ := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(respBody))

		upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
		upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)

		// Invalid tool history is a request error, not an account outage.
		if resp.StatusCode == http.StatusBadRequest && isGeminiModelTurnError(mappedModel, upstreamMsg) {
			return nil, writeGeminiModelTurnError(c, originalModel, nil, nil)
		}
		if resp.StatusCode == http.StatusBadRequest && apicompat.IsGeminiMessagesModel(mappedModel) && isMissingThoughtSignatureError(respBody) {
			setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, "")
			err := errors.New("Gemini requires the original thought_signature. Replay reasoning.encrypted_content with the tool call or start a new conversation")
			writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return nil, err
		}
		safeguardHit := MarkClaudeSafeguardError(c, claudeAccountPlatform(account), resp.StatusCode, respBody, nil)

		// Apply account policies even for statuses outside the default failover list.
		modelKey := mappedModel
		if account.IsBedrock() {
			modelKey = bedrockSchedulingModelKey(ctx, account, originalModel)
			if isBedrockContentFilterError(resp.StatusCode, respBody) {
				setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, "")
				writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", upstreamMsg)
				return nil, fmt.Errorf("bedrock content filter: %s", upstreamMsg)
			}
		}
		shouldDisable := false
		if !safeguardHit && s.rateLimitService != nil {
			shouldDisable = s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody, modelKey)
		}
		if !safeguardHit && (shouldDisable || s.shouldFailoverUpstreamError(resp.StatusCode)) {
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				Kind:               "failover",
				Message:            upstreamMsg,
			})
			return nil, &UpstreamFailoverError{
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				RetryableOnSameAccount: !shouldDisable && account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
			}
		}

		// Non-failover error: keep the upstream status in Ops, but do not leak
		// upstream-only statuses or messages (for example 410 Gone from a
		// migrated base URL) to the client. Configured passthrough rules win.
		setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, "")
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Kind:               "http_error",
			Message:            upstreamMsg,
		})
		if status, errType, errMsg, matched := applyErrorPassthroughRule(
			c, account.Platform, resp.StatusCode, respBody,
			http.StatusBadGateway, "server_error", "Upstream request failed",
		); matched {
			writeResponsesError(c, status, errType, errMsg)
			return nil, fmt.Errorf("upstream error: %d (passthrough rule matched)", resp.StatusCode)
		}

		statusCode, message := mapCompatClientError(resp.StatusCode, upstreamMsg)
		if account != nil && account.IsBedrock() && isBedrockContentFilterError(resp.StatusCode, respBody) && upstreamMsg != "" {
			statusCode, message = http.StatusBadRequest, upstreamMsg
		}
		errCode := "server_error"
		if statusCode == http.StatusBadRequest && GetOpsCyberPolicy(c) != nil {
			errCode = "invalid_request_error"
		}
		writeResponsesError(c, statusCode, errCode, message)
		return nil, fmt.Errorf("upstream error: %d %s", resp.StatusCode, upstreamMsg)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && s.rateLimitService != nil && account.IsAnthropicOAuthOrSetupToken() {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	// Normalize the upstream wire format before the existing Responses converters.
	if account.IsBedrock() {
		resp.Body = &bedrockMessagesReader{Closer: resp.Body, decoder: newBedrockEventStreamDecoder(resp.Body)}
		resp.Header.Set("Content-Type", "text/event-stream")
	} else if isJSONMediaType(resp.Header.Get("Content-Type")) {
		// Some Messages relays ignore stream=true and return a complete message.
		if err := s.normalizeResponsesMessageBody(c, resp); err != nil {
			if messagesBudgetExpired(c) {
				return nil, messagesTimeout()
			}
			return nil, err
		}
	}

	if !stopWatch() || messagesBudgetExpired(c) {
		return nil, messagesTimeout()
	}
	var result *ForwardResult
	var handleErr error
	writerSizeBeforeStream := OpenAICompactKeepaliveAdjustedWrittenSize(c)
	if clientStream {
		result, handleErr = s.handleResponsesStreamingResponseWithState(resp, c, originalModel, mappedModel, reasoningEffort, startTime, clientToolMapping, shouldStore, resolvedInputItems)
	} else {
		result, handleErr = s.handleResponsesBufferedStreamingResponseWithState(resp, c, originalModel, mappedModel, reasoningEffort, startTime, clientToolMapping, shouldStore, resolvedInputItems)
	}
	var sseErr *sseStreamErrorEventError
	switch {
	case errors.As(handleErr, &sseErr):
		var partialUsage *ClaudeUsage
		if result != nil {
			partialUsage = &result.Usage
		} else if sseErr.ObservedUsage != nil {
			partialUsage = sseErr.ObservedUsage
		}
		if MarkClaudeSafeguardError(c, claudeAccountPlatform(account), http.StatusOK, []byte(sseErr.RawData), partialUsage) {
			msg := ""
			if mark := GetOpsCyberPolicy(c); mark != nil {
				msg = mark.Message
			}
			if msg == "" {
				msg = "Request blocked by upstream safeguards"
			}
			setOpsUpstreamError(c, http.StatusBadRequest, msg, truncateString(sseErr.RawData, 2048))
			if OpenAICompactKeepaliveAdjustedWrittenSize(c) == writerSizeBeforeStream {
				writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", msg)
			}
			return result, fmt.Errorf("claude safeguard: %s", msg)
		}
		return nil, s.sseStreamErrorEventFailover(ctx, c, account, resp, sseErr.RawData, mappedModel, OpenAICompactKeepaliveAdjustedWrittenSize(c) != writerSizeBeforeStream)
	case errors.Is(handleErr, errAnthropicNativeFirstContentTimeout):
		if s.rateLimitService != nil && ctx.Err() == nil {
			s.rateLimitService.HandleStreamTimeout(ctx, account, originalModel)
		}
		if messagesBudgetExpired(c) && OpenAICompactKeepaliveAdjustedWrittenSize(c) == writerSizeBeforeStream {
			return nil, messagesTimeout()
		}
		if OpenAICompactKeepaliveAdjustedWrittenSize(c) == writerSizeBeforeStream {
			return nil, newAnthropicResponsesTimeoutFailoverError(
				c, account, resp,
				GatewayFailureReason("stream_first_content_timeout"),
				"upstream stream timed out before first content",
			)
		}
	case errors.Is(handleErr, errAnthropicNativeStreamIdle):
		if s.rateLimitService != nil && ctx.Err() == nil {
			s.rateLimitService.HandleStreamTimeout(ctx, account, originalModel)
		}
		if OpenAICompactKeepaliveAdjustedWrittenSize(c) == writerSizeBeforeStream {
			return nil, newAnthropicResponsesTimeoutFailoverError(
				c, account, resp,
				GatewayFailureReason("stream_data_interval_timeout"),
				"upstream stream timed out before visible output",
			)
		}
	}

	var emptyErr *anthropicResponsesEmptyError
	if errors.As(handleErr, &emptyErr) {
		logger.L().Warn("forward_as_responses: upstream completed without visible text or a tool call",
			zap.Int64("account_id", account.ID),
			zap.String("original_model", originalModel),
			zap.String("mapped_model", mappedModel),
			zap.String("request_id", emptyErr.requestID),
			zap.String("stop_reason", emptyErr.stopReason),
			zap.Int("output_tokens", emptyErr.outputTokens),
			zap.Int("reasoning_tokens", emptyErr.reasoningTokens),
			zap.Int("output_items", emptyErr.outputItems),
			zap.Bool("client_stream", clientStream),
			zap.Bool("client_output_started", emptyErr.clientOutputStarted),
		)
		if !emptyErr.clientOutputStarted {
			mark := GetOpsCyberPolicy(c)
			if emptyErr.stopReason == "refusal" || (mark != nil && mark.Code == "refusal") {
				const message = "Upstream declined the request (stop_reason=refusal)"
				setOpsUpstreamError(c, http.StatusBadRequest, message, "")
				writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", message)
				return nil, errors.New(message)
			}
			return nil, newAnthropicResponsesEmptyFailoverError(c, account, emptyErr.requestID, emptyErr.stopReason)
		}
	}

	if result != nil {
		UpdateOpsCyberPolicyUsage(c, result.Usage.InputTokens+result.Usage.CacheCreationInputTokens+result.Usage.CacheReadInputTokens, result.Usage.OutputTokens)
	}
	return result, handleErr
}

func (s *GatewayService) normalizeResponsesMessageBody(c *gin.Context, resp *http.Response) error {
	reader := bufio.NewReader(resp.Body)
	prefix, _ := reader.Peek(6)
	if bytes.HasPrefix(prefix, []byte("data:")) || bytes.HasPrefix(prefix, []byte("event:")) || bytes.HasPrefix(prefix, []byte(":")) {
		// A mislabeled event stream must still stream without buffering.
		resp.Body = struct {
			io.Reader
			io.Closer
		}{reader, resp.Body}
		return nil
	}
	raw, err := ReadUpstreamResponseBody(reader, s.cfg, c, func(c *gin.Context) {
		writeResponsesError(c, http.StatusBadGateway, "server_error", "Upstream response body too large")
	})
	if err != nil {
		return err
	}
	if gjson.GetBytes(raw, "type").String() == "error" {
		var compacted bytes.Buffer
		if json.Compact(&compacted, raw) == nil {
			var sseBuf bytes.Buffer
			sseBuf.WriteString("data: ")
			sseBuf.Write(compacted.Bytes())
			sseBuf.WriteString("\n\n")
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(&sseBuf)
			return nil
		}
	}
	var msg apicompat.AnthropicResponse
	if json.Unmarshal(raw, &msg) != nil || msg.Type != "message" || msg.Content == nil {
		writeResponsesError(c, http.StatusBadGateway, "server_error", "Invalid Anthropic Messages response")
		return errors.New("invalid Anthropic Messages response")
	}
	// Reuse both converters, including tool restoration, usage and stop semantics.
	var events bytes.Buffer
	encoder := json.NewEncoder(&events)
	emit := func(event apicompat.AnthropicStreamEvent) {
		events.WriteString("data: ")
		_ = encoder.Encode(event)
		events.WriteByte('\n')
	}
	blocks := msg.Content
	msg.Content = nil
	emit(apicompat.AnthropicStreamEvent{Type: "message_start", Message: &msg})
	for i, block := range blocks {
		text := block.Text
		block.Text = ""
		emit(apicompat.AnthropicStreamEvent{Type: "content_block_start", Index: &i, ContentBlock: &block})
		if text != "" {
			emit(apicompat.AnthropicStreamEvent{Type: "content_block_delta", Index: &i, Delta: &apicompat.AnthropicDelta{Type: "text_delta", Text: text}})
		}
		emit(apicompat.AnthropicStreamEvent{Type: "content_block_stop", Index: &i})
	}
	emit(apicompat.AnthropicStreamEvent{Type: "message_delta", Delta: &apicompat.AnthropicDelta{StopReason: apicompat.AnthropicStopReasonString(msg.StopReason)}, Usage: &msg.Usage})
	emit(apicompat.AnthropicStreamEvent{Type: "message_stop"})
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(&events)
	return nil
}

func (s *GatewayService) sendResponsesAsMessages(ctx context.Context, c *gin.Context, account *Account, anthropicBody []byte, originalModel, mappedModel string, shouldMimicClaudeCode bool) (*http.Response, []byte, error) {
	const reqStream = true
	if account.IsBedrock() {
		resp, err := s.sendBedrockMessages(ctx, c, account, anthropicBody, originalModel, mappedModel, reqStream)
		return resp, anthropicBody, err
	}

	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, nil, fmt.Errorf("get access token: %w", err)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	// Recover a concurrent token rotation once.
	var upstreamReq *http.Request
	var forwardedBody []byte
	var resp *http.Response
	for retriedRotatedToken := false; ; {
		upstreamReq, forwardedBody, err = s.buildUpstreamRequest(ctx, c, account, anthropicBody, token, tokenType, mappedModel, reqStream, shouldMimicClaudeCode)
		if err != nil {
			return nil, nil, fmt.Errorf("build upstream request: %w", err)
		}
		resp, err = s.httpUpstream.DoWithTLS(upstreamReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if messagesBudgetExpired(c) {
				return nil, nil, messagesTimeout()
			}
			return nil, nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
				UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
			}, transportFailoverSpec{
				Reason:       GatewayFailureReason("anthropic_forward_responses_transport"),
				ResponseBody: openAITransportFailoverBody,
			})
		}
		if resp.StatusCode == http.StatusUnauthorized && !retriedRotatedToken {
			if rotatedToken := s.rotatedClaudeAccessToken(ctx, account, token); rotatedToken != "" {
				_ = resp.Body.Close()
				token = rotatedToken
				retriedRotatedToken = true
				continue
			}
		}
		break
	}
	return resp, forwardedBody, nil
}

// Codex can pin the top-level effort for prompt caching. Read the active
// (already policy-adjusted) turn before mapping the model or dropping input items.
func applyResponsesTurnEffort(req *apicompat.ResponsesRequest, body []byte) {
	_, effort := latestResponsesInputEffort(body, recognizedResponsesEffort(req.Model))
	if effort == "" && (req.Reasoning == nil || req.Reasoning.Effort == "") {
		effort = gjson.GetBytes(body, "reasoning_effort").Str
	}
	if normalized := normalizeReasoningEffortMappingSource(effort); normalized != "" {
		if req.Reasoning == nil {
			req.Reasoning = &apicompat.ResponsesReasoning{}
		}
		req.Reasoning.Effort = normalized
	}
}

func adaptResponsesClientToolsForAnthropic(body []byte) ([]byte, apicompat.ResponsesClientToolMapping, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var requestBody map[string]any
	if err := decoder.Decode(&requestBody); err != nil {
		return body, apicompat.ResponsesClientToolMapping{}, err
	}
	additionalToolsChanged, err := liftResponsesAdditionalTools(requestBody)
	if err != nil {
		return body, apicompat.ResponsesClientToolMapping{}, err
	}

	mapping, changed, err := apicompat.AdaptResponsesClientToolsWithCustomNamespaces(requestBody)
	if err != nil {
		return body, apicompat.ResponsesClientToolMapping{}, err
	}
	changed = changed || additionalToolsChanged
	if !changed {
		return body, mapping, nil
	}
	rebuilt, err := json.Marshal(requestBody)
	if err != nil {
		return body, apicompat.ResponsesClientToolMapping{}, err
	}
	return rebuilt, mapping, nil
}

func liftResponsesAdditionalTools(requestBody map[string]any) (bool, error) {
	input, ok := requestBody["input"].([]any)
	if !ok {
		return false, nil
	}

	tools, _ := requestBody["tools"].([]any)
	kept := make([]any, 0, len(input))
	changed := false
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || strings.TrimSpace(fmt.Sprint(item["type"])) != "additional_tools" {
			kept = append(kept, raw)
			continue
		}
		additional, ok := item["tools"].([]any)
		if !ok {
			return false, fmt.Errorf("additional_tools.tools must be an array")
		}
		tools = append(tools, additional...)
		changed = true
	}
	if !changed {
		return false, nil
	}
	requestBody["tools"] = dedupeDeepSeekCodexLiftedTools(tools)
	requestBody["input"] = kept
	return true, nil
}

// ExtractResponsesReasoningEffortFromBody reads Responses API reasoning.effort
// and normalizes it for usage logging.
func ExtractResponsesReasoningEffortFromBody(body []byte, modelCandidates ...string) *string {
	model := firstNonEmpty(modelCandidates...)
	if model == "" {
		model = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	}
	if _, inputEffort := latestResponsesInputEffort(body, recognizedResponsesEffort(model)); inputEffort != "" {
		normalized := normalizeOpenAIUsageReasoningEffort(inputEffort, model)
		if normalized == "" {
			return nil
		}
		return &normalized
	}
	if hasGPT63ModelCandidate(model) && hasResponsesExperimentalPersistent(body) {
		value := ReasoningEffortPersistent
		return &value
	}
	raw := strings.TrimSpace(gjson.GetBytes(body, "reasoning.effort").String())
	if raw == "" {
		raw = strings.TrimSpace(gjson.GetBytes(body, "reasoning_effort").String())
	}
	if raw == "" {
		return nil
	}
	normalized := normalizeOpenAIUsageReasoningEffort(raw, model)
	if normalized == "" {
		return nil
	}
	return &normalized
}

func mergeAnthropicUsage(dst *ClaudeUsage, src apicompat.AnthropicUsage) {
	if dst == nil {
		return
	}

	cacheReadTokens := max(src.CacheReadInputTokens, 0)
	hasCacheReadTokens := src.CacheReadInputTokensPresent || src.CacheReadInputTokens != 0
	if cacheReadTokens == 0 && (src.CachedTokensPresent || src.CachedTokens != 0) {
		cacheReadTokens = max(src.CachedTokens, 0)
		hasCacheReadTokens = true
	}
	if cacheReadTokens == 0 && src.PromptTokensDetails != nil && (src.PromptTokensDetails.CachedTokensPresent || src.PromptTokensDetails.CachedTokens != 0) {
		cacheReadTokens = max(src.PromptTokensDetails.CachedTokens, 0)
		hasCacheReadTokens = true
	}
	if cacheReadTokens == 0 && src.PromptCacheHitTokens != nil {
		cacheReadTokens = max(*src.PromptCacheHitTokens, 0)
		hasCacheReadTokens = true
	}
	mergeAnthropicCacheCreationUsage(dst, src)

	// Some Anthropic-compatible providers retain OpenAI-style prompt/cache
	// fields. Prefer those authoritative totals or hit/miss buckets over the
	// overloaded input_tokens field. This covers Kimi's changing stream
	// semantics as well as GLM/DeepSeek cache aliases.
	if src.PromptTokens <= 0 && src.PromptCacheHitTokens == nil && src.PromptCacheMissTokens == nil && !dst.promptTotalPresent {
		// Without an authoritative prompt total or miss bucket, input_tokens is
		// provider-specific: it may already be the uncached bucket, or it may be
		// a total from an earlier event. Do not infer a subtraction merely because
		// a later event contains cache buckets; that would corrupt providers whose
		// stream uses independent input and cache fields.
		if src.InputTokens > 0 {
			dst.InputTokens = src.InputTokens
		}
	}
	if hasCacheReadTokens && (cacheReadTokens > 0 || dst.CacheReadInputTokens <= 0) {
		dst.CacheReadInputTokens = cacheReadTokens
	}
	normalizeAnthropicPromptTotal(dst, src.PromptTokens, src.PromptCacheMissTokens)
	if src.OutputTokens > 0 {
		dst.OutputTokens = src.OutputTokens
	}
	if src.OutputTokensDetails != nil {
		dst.thinkingTokens = src.OutputTokensDetails.ThinkingTokens
		dst.thinkingTokensPresent = true
	}
}

func normalizeAnthropicPromptTotal(usage *ClaudeUsage, promptTokens int, promptCacheMissTokens *int) {
	if promptCacheMissTokens != nil {
		usage.promptTotalPresent = false
		usage.InputTokens = max(*promptCacheMissTokens, 0)
		return
	}
	if promptTokens > 0 {
		usage.promptTotalTokens = promptTokens
		usage.promptTotalPresent = true
	}
	if usage.promptTotalPresent {
		usage.InputTokens = max(usage.promptTotalTokens-usage.CacheReadInputTokens-usage.CacheCreationInputTokens, 0)
	}
}

func mergeAnthropicCacheCreationUsage(dst *ClaudeUsage, src apicompat.AnthropicUsage) {
	if src.HasCacheCreationInputTokens() && (src.CacheCreationInputTokens > 0 || dst.CacheCreationInputTokens <= 0) {
		dst.CacheCreationInputTokens = max(src.CacheCreationInputTokens, 0)
		dst.cacheCreationInputTokensPresent = true
		dst.cacheCreationInputTokensFromDetails = false
	}
	if src.CacheCreation != nil {
		if src.CacheCreation.Ephemeral5mInputTokens != nil {
			dst.CacheCreation5mTokens = max(*src.CacheCreation.Ephemeral5mInputTokens, 0)
		}
		if src.CacheCreation.Ephemeral1hInputTokens != nil {
			dst.CacheCreation1hTokens = max(*src.CacheCreation.Ephemeral1hInputTokens, 0)
		}
		if (!dst.cacheCreationInputTokensPresent || dst.cacheCreationInputTokensFromDetails || dst.CacheCreationInputTokens <= 0) && (src.CacheCreation.Ephemeral5mInputTokens != nil || src.CacheCreation.Ephemeral1hInputTokens != nil) {
			dst.CacheCreationInputTokens = dst.CacheCreation5mTokens + dst.CacheCreation1hTokens
			dst.cacheCreationInputTokensFromDetails = true
		}
	}
}

func mergeRawAnthropicCacheCreationUsage(node gjson.Result, dst *ClaudeUsage) {
	aggregate := node.Get("cache_creation_input_tokens")
	usage := apicompat.AnthropicUsage{
		CacheCreationInputTokens:        int(aggregate.Int()),
		CacheCreationInputTokensPresent: aggregate.Exists() && aggregate.Type != gjson.Null,
		CacheCreation:                   &apicompat.AnthropicCacheCreation{},
	}
	if tokens := node.Get("cache_creation.ephemeral_5m_input_tokens"); tokens.Exists() && tokens.Type != gjson.Null {
		value := int(tokens.Int())
		usage.CacheCreation.Ephemeral5mInputTokens = &value
	}
	if tokens := node.Get("cache_creation.ephemeral_1h_input_tokens"); tokens.Exists() && tokens.Type != gjson.Null {
		value := int(tokens.Int())
		usage.CacheCreation.Ephemeral1hInputTokens = &value
	}
	mergeAnthropicCacheCreationUsage(dst, usage)
}

func syncAnthropicResponsesUsage(state *apicompat.AnthropicEventToResponsesState, usage ClaudeUsage) {
	state.InputTokens = usage.InputTokens
	state.OutputTokens = usage.OutputTokens
	state.CacheReadInputTokens = usage.CacheReadInputTokens
	state.CacheCreationInputTokens = usage.CacheCreationInputTokens
}

func normalizeAnthropicEventUsageForResponses(event *apicompat.AnthropicStreamEvent, usage ClaudeUsage) {
	normalize := func(dst *apicompat.AnthropicUsage) {
		if dst == nil {
			return
		}
		dst.InputTokens = usage.InputTokens
		dst.OutputTokens = usage.OutputTokens
		dst.CacheReadInputTokens = usage.CacheReadInputTokens
		dst.CacheCreationInputTokens = usage.CacheCreationInputTokens
		dst.CacheCreationInputTokensPresent = true
		dst.CacheCreation = nil
		if usage.thinkingTokensPresent {
			dst.OutputTokensDetails = &apicompat.AnthropicOutputTokensDetails{ThinkingTokens: usage.thinkingTokens}
		}
	}
	normalize(event.Usage)
	if event.Message != nil {
		normalize(&event.Message.Usage)
	}
}

// parseAnthropicSSEField parses an SSE field line in the form "field:value" or "field: value".
// According to the SSE spec (https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation),
// the space after the colon is optional. This function handles both formats.
func parseAnthropicSSEField(line, field string) (string, bool) {
	prefix := field + ":"
	if !strings.HasPrefix(line, prefix) {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(line, prefix)), true
}

// handleResponsesBufferedStreamingResponse reads all Anthropic SSE events from
// the upstream streaming response, assembles them into a complete Anthropic
// response, converts to Responses API JSON format, and writes it to the client.
func (s *GatewayService) handleResponsesBufferedStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	mappedModel string,
	reasoningEffort *string,
	startTime time.Time,
	clientToolMapping apicompat.ResponsesClientToolMapping,
) (*ForwardResult, error) {
	return s.handleResponsesBufferedStreamingResponseWithState(resp, c, originalModel, mappedModel, reasoningEffort, startTime, clientToolMapping, false, nil)
}

func (s *GatewayService) handleResponsesBufferedStreamingResponseWithState(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	mappedModel string,
	reasoningEffort *string,
	startTime time.Time,
	clientToolMapping apicompat.ResponsesClientToolMapping,
	storeResponseState bool,
	resolvedInputItems []json.RawMessage,
) (*ForwardResult, error) {
	observer := beginUpstreamResponseModelObservation(c)
	requestID := resp.Header.Get("x-request-id")

	streamStatus := newAnthropicCompatStream(s.cfg, c, resp, "forward_as_responses buffered", requestID)
	// Non-streaming disconnect drain is managed by the handler.
	streamStatus.clientGone = nil
	defer streamStatus.stop()
	streamStatus.protectResponsesOutput(c)
	var finalResp *apicompat.AnthropicResponse
	var usage ClaudeUsage

	for {
		line, ok := streamStatus.nextLine()
		if !ok {
			break
		}
		payload, ok := parseAnthropicSSEField(line, "data")
		if !ok || payload == "" {
			continue
		}
		if payload == "[DONE]" {
			streamStatus.sawTerminal = true
			break
		}

		var event apicompat.AnthropicStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			logger.L().Warn("forward_as_responses buffered: failed to parse event",
				zap.Error(err),
				zap.String("request_id", requestID),
				zap.String("event_type", event.Type),
			)
			continue
		}

		observer.ObserveAnthropic([]byte(payload))
		MarkClaudeRefusalPayload(c, "", []byte(payload), &usage)
		streamStatus.observe(&event, payload)
		if streamStatus.upstreamErrType != "" || event.Type == "message_stop" {
			break
		}
		if event.Type != "ping" && event.Type != "message_start" {
			streamStatus.markRealContent()
		}
		if b := event.ContentBlock; b != nil && (b.Type == "tool_use" || b.Type == "server_tool_use" || strings.TrimSpace(b.Text) != "") {
			streamStatus.stopVisibleTimer()
		}
		if d := event.Delta; d != nil && d.Type == "text_delta" && strings.TrimSpace(d.Text) != "" {
			streamStatus.stopVisibleTimer()
		}

		// message_start carries the initial response structure
		if event.Type == "message_start" && event.Message != nil {
			finalResp = event.Message
			mergeAnthropicUsage(&usage, event.Message.Usage)
		}

		// message_delta carries final usage and stop_reason
		if event.Type == "message_delta" {
			if event.Usage != nil {
				mergeAnthropicUsage(&usage, *event.Usage)
			}
			if event.Delta != nil && event.Delta.StopReason != "" && finalResp != nil {
				finalResp.StopReason = apicompat.AnthropicStopReasonPtr(event.Delta.StopReason)
			}
		}

		if responsesFinalDelta(&event) {
			break
		}

		// Accumulate content blocks
		if event.Type == "content_block_start" && event.ContentBlock != nil && finalResp != nil {
			finalResp.Content = append(finalResp.Content, *event.ContentBlock)
		}
		if event.Type == "content_block_delta" && event.Delta != nil && finalResp != nil && event.Index != nil {
			idx := *event.Index
			if idx == len(finalResp.Content) && event.Delta.Type == "text_delta" {
				finalResp.Content = append(finalResp.Content, apicompat.AnthropicContentBlock{Type: "text"})
			}
			if idx >= 0 && idx < len(finalResp.Content) {
				switch event.Delta.Type {
				case "text_delta":
					finalResp.Content[idx].Text += event.Delta.Text
				case "thinking_delta":
					finalResp.Content[idx].Thinking += event.Delta.Thinking
				case "signature_delta":
					finalResp.Content[idx].Signature += event.Delta.Signature
				case "input_json_delta":
					finalResp.Content[idx].Input = appendRawJSON(finalResp.Content[idx].Input, event.Delta.PartialJSON)
				}
			}
		}
	}

	if failure := streamStatus.failure(); failure != nil {
		_ = resp.Body.Close()
		if !streamStatus.visibleDeadline.IsZero() && replayableResponsesInterruption(failure) {
			return nil, &anthropicResponsesEmptyError{requestID: requestID, stopReason: failure.errType, cause: failure.err}
		}
		if isGeminiModelTurnError(mappedModel, streamStatus.upstreamErrMessage) {
			return nil, writeGeminiModelTurnError(c, originalModel, nil, nil)
		}
		var sseErr *sseStreamErrorEventError
		if errors.As(failure.err, &sseErr) {
			if sseErr.ObservedUsage == nil && usage.hasObservedTokens() {
				usageCopy := usage
				sseErr.ObservedUsage = &usageCopy
			}
			return nil, failure.err
		}
		if errors.Is(failure.err, errAnthropicNativeFirstContentTimeout) || errors.Is(failure.err, errAnthropicNativeStreamIdle) {
			return nil, failure.err
		}
		statusCode, errCode := http.StatusBadGateway, "server_error"
		if streamStatus.upstreamErrPayload != "" && MarkClaudeSafeguardError(c, "", http.StatusOK, []byte(streamStatus.upstreamErrPayload), &usage) {
			statusCode, errCode = http.StatusBadRequest, "invalid_request_error"
		}
		writeResponsesError(c, statusCode, errCode, failure.message)
		res := &ForwardResult{
			UpstreamResponseModel:         observer.Model(),
			UpstreamResponseModelConflict: observer.Conflict(),
			UpstreamResponseServiceTier:   observer.ServiceTier(),
			RequestID:                     requestID, UpstreamHeaders: resp.Header, Usage: usage,
			Model: originalModel, UpstreamModel: mappedModel, ReasoningEffort: reasoningEffort,
			Duration: time.Since(startTime),
		}
		// A corrected cache counter may legitimately reach zero before EOF.
		if !res.Usage.hasObservedTokens() && !usage.cacheCreationInputTokensFromDetails && !usage.cacheCreationInputTokensPresent {
			return nil, failure.err
		}
		return res, failure.err
	}

	if finalResp == nil {
		return nil, &anthropicResponsesEmptyError{requestID: requestID}
	}

	// Update usage from accumulated delta
	normalizeAnthropicEventUsageForResponses(&apicompat.AnthropicStreamEvent{Message: finalResp}, usage)

	// Convert to Responses format
	if isClaude55SignedThinkingModel(mappedModel) || apicompat.IsGeminiMessagesModel(mappedModel) {
		finalResp.Model = mappedModel
	}
	responsesResp := apicompat.AnthropicToResponsesResponse(finalResp)
	responsesResp.Model = originalModel // Use original model name

	if isAnthropicResponsesEmptyTerminal(responsesResp, apicompat.AnthropicStopReasonString(finalResp.StopReason)) {
		UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
		reasoningTokens := usage.thinkingTokens
		if reasoningTokens == 0 && responsesResp.Usage != nil && responsesResp.Usage.OutputTokensDetails != nil {
			reasoningTokens = responsesResp.Usage.OutputTokensDetails.ReasoningTokens
		}
		return nil, &anthropicResponsesEmptyError{
			stopReason:          apicompat.AnthropicStopReasonString(finalResp.StopReason),
			requestID:           requestID,
			outputTokens:        usage.OutputTokens,
			reasoningTokens:     reasoningTokens,
			outputItems:         len(responsesResp.Output),
			clientOutputStarted: false,
		}
	}

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	// 非流式响应必须是 application/json。上游被强制流式后会返回
	// Content-Type: text/event-stream，经 WriteFilteredHeaders 透传后会污染
	// 响应头；而 c.Data/c.JSON 走 Gin 的 writeContentType（仅当头不存在时才设置），
	// 无法覆盖已存在的 SSE 头。这里显式 Set 强制改回 JSON，避免下游中间层
	// （如 new-api）按 Content-Type 误判为流式。
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	if respBytes, err := json.Marshal(responsesResp); err == nil {
		respBytes = reverseToolNamesIfPresent(c, respBytes)
		respBytes, _, err = apicompat.RestoreResponsesClientToolPayload(respBytes, clientToolMapping)
		if err != nil {
			return nil, fmt.Errorf("restore responses client tools: %w", err)
		}
		if storeResponseState {
			var restoredResp apicompat.ResponsesResponse
			if json.Unmarshal(respBytes, &restoredResp) == nil && restoredResp.ID != "" {
				saveStatelessResponsesState(c.Request.Context(), c, s.cache, &s.localResponsesState, restoredResp.ID, resolvedInputItems, restoredResp.Output)
			}
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", respBytes)
	} else {
		if storeResponseState && responsesResp.ID != "" {
			saveStatelessResponsesState(c.Request.Context(), c, s.cache, &s.localResponsesState, responsesResp.ID, resolvedInputItems, responsesResp.Output)
		}
		c.JSON(http.StatusOK, responsesResp)
	}

	return &ForwardResult{
		UpstreamResponseModel:         observer.Model(),
		UpstreamResponseModelConflict: observer.Conflict(),
		UpstreamResponseServiceTier:   observer.ServiceTier(),
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		UpstreamModel:                 mappedModel,
		ReasoningEffort:               reasoningEffort,
		Stream:                        false,
		Duration:                      time.Since(startTime),
	}, nil
}

// handleResponsesStreamingResponse reads Anthropic SSE events from upstream,
// converts each to Responses SSE events, and writes them to the client.
func (s *GatewayService) handleResponsesStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	mappedModel string,
	reasoningEffort *string,
	startTime time.Time,
	clientToolMapping apicompat.ResponsesClientToolMapping,
) (*ForwardResult, error) {
	return s.handleResponsesStreamingResponseWithState(resp, c, originalModel, mappedModel, reasoningEffort, startTime, clientToolMapping, false, nil)
}

func (s *GatewayService) handleResponsesStreamingResponseWithState(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	mappedModel string,
	reasoningEffort *string,
	startTime time.Time,
	clientToolMapping apicompat.ResponsesClientToolMapping,
	storeResponseState bool,
	resolvedInputItems []json.RawMessage,
) (*ForwardResult, error) {
	observer := beginUpstreamResponseModelObservation(c)
	requestID := resp.Header.Get("x-request-id")

	writerSizeBeforeStream := OpenAICompactKeepaliveAdjustedWrittenSize(c)
	headersWritten := false
	ensureSSEHeaders := func() {
		if headersWritten {
			return
		}
		headersWritten = true
		StopOpenAICompactSSEKeepaliveCommitted(c)
		if c.Writer.Written() {
			return
		}
		if s.responseHeaderFilter != nil {
			responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
		}
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("X-Accel-Buffering", "no")
		c.Writer.WriteHeader(http.StatusOK)
	}

	state := apicompat.NewAnthropicEventToResponsesState()
	state.Model = originalModel
	state.ThinkingModel = mappedModel
	state.PreserveThinkingSignatures = isClaude55SignedThinkingModel(mappedModel) || apicompat.IsGeminiMessagesModel(mappedModel)
	clientToolRestorer := apicompat.NewResponsesClientToolStreamRestorer(clientToolMapping)
	toolNameRestorer := newToolNameStreamRestorer(toolNameRewriteFromContext(c))
	var usage ClaudeUsage
	var firstTokenMs *int

	stream := newAnthropicCompatStream(s.cfg, c, resp, "forward_as_responses", requestID)
	defer stream.stop()
	stream.protectResponsesOutput(c)

	resultWithUsage := func() *ForwardResult {
		return &ForwardResult{
			UpstreamResponseModel:         observer.Model(),
			UpstreamResponseModelConflict: observer.Conflict(),
			UpstreamResponseServiceTier:   observer.ServiceTier(),
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			Usage:                         usage,
			Model:                         originalModel,
			UpstreamModel:                 mappedModel,
			ReasoningEffort:               reasoningEffort,
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
			ClientDisconnect:              stream.clientDisconnected,
		}
	}

	emptyCompletion := false
	visibleOutputCommitted := false
	bufferedPreVisible := make([]apicompat.ResponsesStreamEvent, 0, 8)
	bufferedPreVisibleBytes := 0
	writeResponsesEvent := func(evt apicompat.ResponsesStreamEvent) (bool, bool) {
		payload, err := json.Marshal(evt)
		if err != nil {
			logger.L().Warn("forward_as_responses stream: failed to marshal event",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
			return false, true
		}
		payload = reverseToolNamesIfPresent(c, payload)
		payloads, _, err := clientToolRestorer.RestoreEvent(payload)
		if err != nil {
			logger.L().Warn("forward_as_responses stream: failed to restore client tools",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
			return false, true
		}
		wrote := false
		for _, restored := range payloads {
			ensureSSEHeaders()
			eventType := gjson.GetBytes(restored, "type").String()
			if storeResponseState && eventType == "response.completed" {
				var completedEvt struct {
					Response *apicompat.ResponsesResponse `json:"response"`
				}
				if json.Unmarshal(restored, &completedEvt) == nil && completedEvt.Response != nil && completedEvt.Response.ID != "" {
					saveStatelessResponsesState(c.Request.Context(), c, s.cache, &s.localResponsesState, completedEvt.Response.ID, resolvedInputItems, completedEvt.Response.Output)
				}
			}
			if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", eventType, restored); err != nil {
				stream.markClientDisconnected()
				return wrote, false
			}
			wrote = true
		}
		return wrote, true
	}

	flushBufferedPreVisible := func(wrote *bool) bool {
		visibleOutputCommitted = true
		for _, buffered := range bufferedPreVisible {
			w, ok := writeResponsesEvent(buffered)
			if w {
				*wrote = true
			}
			if !ok {
				bufferedPreVisible = nil
				bufferedPreVisibleBytes = 0
				return false
			}
		}
		bufferedPreVisible = nil
		bufferedPreVisibleBytes = 0
		return true
	}

	emitResponsesEvents := func(events []apicompat.ResponsesStreamEvent) {
		wrote := false
		for _, evt := range events {
			if (evt.Type == "response.completed" || evt.Type == "response.incomplete") && isAnthropicResponsesEmptyTerminal(evt.Response, state.StopReason) {
				emptyCompletion = true
				if state.SequenceNumber > 0 {
					state.SequenceNumber--
				}
				break
			}
			visible := isVisibleOrTerminalResponsesEvent(evt)
			if visible {
				stream.stopVisibleTimer()
			}
			if !visibleOutputCommitted {
				if !visible {
					evtSize := estimateResponsesStreamEventBytes(evt)
					if len(bufferedPreVisible)+1 <= maxResponsesPreVisibleBufferEvents &&
						bufferedPreVisibleBytes+evtSize <= maxResponsesPreVisibleBufferBytes {
						bufferedPreVisible = append(bufferedPreVisible, evt)
						bufferedPreVisibleBytes += evtSize
						continue
					}
					// Buffer ceiling reached on an unusually large reasoning/whitespace
					// stream: fall back to immediate streaming to bound memory usage.
				}
				if !flushBufferedPreVisible(&wrote) {
					return
				}
			}
			w, ok := writeResponsesEvent(evt)
			if w {
				wrote = true
			}
			if !ok {
				return
			}
		}
		if wrote {
			c.Writer.Flush()
		}
	}

	// processEvent handles a single parsed Anthropic SSE event.
	processEvent := func(event *apicompat.AnthropicStreamEvent) {
		// Extract usage from message_delta
		if event.Type == "message_delta" && event.Usage != nil {
			mergeAnthropicUsage(&usage, *event.Usage)
		}
		// Also capture usage from message_start
		if event.Type == "message_start" && event.Message != nil {
			mergeAnthropicUsage(&usage, event.Message.Usage)
		}
		if event.Type != "message_start" && event.Type != "ping" {
			stream.markRealContent()
			if firstTokenMs == nil {
				ms := int(time.Since(startTime).Milliseconds())
				firstTokenMs = &ms
			}
		}
		if stream.clientDisconnected {
			return
		}

		// Keep the terminal Responses usage aligned with the normalized billing
		// buckets. Normalize the converter input too, so message handlers cannot
		// restore the provider's overlapping raw input total.
		syncAnthropicResponsesUsage(state, usage)
		normalizeAnthropicEventUsageForResponses(event, usage)

		// Convert to Responses events
		events := apicompat.AnthropicEventToResponsesEvents(event, state)
		emitResponsesEvents(events)
	}

	finalizeStream := func() (*ForwardResult, error) {
		if failure := stream.failure(); failure != nil {
			if isGeminiModelTurnError(mappedModel, stream.upstreamErrMessage) {
				if !visibleOutputCommitted {
					state.SequenceNumber = 0
				}
				return nil, writeGeminiModelTurnError(c, originalModel, state, clientToolRestorer)
			}
			// Pre-content / pre-visible timeouts with 0 bytes written to the client
			// return cleanly without writing SSE headers or a failure frame so
			// ForwardAsResponses can convert them into 0-byte 504 failover errors.
			if OpenAICompactKeepaliveAdjustedWrittenSize(c) == writerSizeBeforeStream {
				if errors.Is(failure.err, errAnthropicNativeFirstContentTimeout) || errors.Is(failure.err, errAnthropicNativeStreamIdle) {
					return nil, failure.err
				}
				if replayableResponsesInterruption(failure) {
					return nil, &anthropicResponsesEmptyError{requestID: requestID, stopReason: failure.errType, cause: failure.err}
				}
			}
			return finishAnthropicCompatStreamFailure(c, writerSizeBeforeStream, failure, resultWithUsage(), func() {
				ensureSSEHeaders()
				if !visibleOutputCommitted {
					state.SequenceNumber = 0
				}
				writeAnthropicCompatResponsesStreamFailure(c, state, clientToolRestorer, failure)
			})
		}
		if stream.clientDisconnected {
			return resultWithUsage(), nil
		}
		if !emptyCompletion {
			if finalEvents := apicompat.FinalizeAnthropicResponsesStream(state); len(finalEvents) > 0 {
				emitResponsesEvents(finalEvents)
			}
		}
		if emptyCompletion || !state.CompletedSent {
			UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
			clientOutputStarted := OpenAICompactKeepaliveAdjustedWrittenSize(c) != writerSizeBeforeStream
			emptyErr := &anthropicResponsesEmptyError{
				stopReason:          state.StopReason,
				requestID:           requestID,
				outputTokens:        usage.OutputTokens,
				reasoningTokens:     state.ReasoningTokens,
				outputItems:         len(state.Outputs),
				clientOutputStarted: clientOutputStarted,
			}
			if clientOutputStarted {
				ensureSSEHeaders()
				errType := "server_error"
				errMsg := anthropicResponsesEmptyMessage
				mark := GetOpsCyberPolicy(c)
				if state.StopReason == "refusal" || (mark != nil && mark.Code == "refusal") {
					errType = "invalid_request_error"
					errMsg = "Upstream declined the request (stop_reason=refusal)"
				}
				writeAnthropicCompatResponsesStreamFailure(c, state, clientToolRestorer, &anthropicCompatStreamFailure{
					err:     emptyErr,
					errType: errType,
					message: errMsg,
				})
				res := resultWithUsage()
				if !res.Usage.hasObservedTokens() {
					return nil, emptyErr
				}
				return res, emptyErr
			}
			return nil, emptyErr
		}
		return resultWithUsage(), nil
	}

	// Read Anthropic SSE events
	consecutiveNonDataLines := 0
	for {
		line, ok := stream.nextLine()
		if !ok {
			break
		}
		payload, ok := parseAnthropicSSEField(line, "data")
		if !ok || payload == "" {
			trimmed := strings.TrimSpace(line)
			isPingOrComment := strings.HasPrefix(trimmed, ":")
			if !isPingOrComment {
				if eventName, ok := parseAnthropicSSEField(line, "event"); ok && strings.EqualFold(strings.TrimSpace(eventName), "ping") {
					isPingOrComment = true
				}
			}
			consecutiveNonDataLines++
			// Only check wall-clock timeouts on explicit ping/comment lines or
			// sustained blank/non-data floods, so a leading blank line or
			// "event: content_block_delta" before an already-buffered "data:" line
			// preserves the pump's 10ms boundary grace.
			if (isPingOrComment || consecutiveNonDataLines > 4) && stream.checkPreContentOrIdleTimeout() {
				break
			}
			continue
		}
		consecutiveNonDataLines = 0
		if payload == "[DONE]" {
			break
		}

		var restored [2][]byte
		n := 1
		if toolNameRestorer == nil {
			restored[0] = streamEventBytes(payload)
		} else {
			n = toolNameRestorer.restoreInto(streamEventBytes(payload), &restored)
		}
		timedOut := false
		for _, payload := range restored[:n] {
			var event apicompat.AnthropicStreamEvent
			if err := json.Unmarshal(payload, &event); err != nil {
				logger.L().Warn("forward_as_responses stream: failed to parse event",
					zap.Error(err),
					zap.String("request_id", requestID),
					zap.String("event_type", event.Type),
				)
				if stream.checkPreContentOrIdleTimeout() {
					timedOut = true
					break
				}
				continue
			}

			if event.Type == "ping" {
				if stream.checkPreContentOrIdleTimeout() {
					timedOut = true
					break
				}
				continue
			}

			observer.ObserveAnthropic(payload)
			MarkClaudeRefusalPayload(c, "", payload, &usage)
			stream.observe(&event, string(payload))
			if stream.upstreamErrType != "" {
				break
			}
			terminal := event.Type == "message_stop" || responsesFinalDelta(&event)
			if terminal {
				flushToolNameCarry(c, state.CreatedSent || OpenAICompactKeepaliveAdjustedWrittenSize(c) != writerSizeBeforeStream, toolNameRestorer, processEvent)
			}
			processEvent(&event)
			if terminal {
				return finalizeStream()
			}
		}
		if stream.upstreamErrType != "" || timedOut {
			break
		}
	}

	shouldFlushCarry := OpenAICompactKeepaliveAdjustedWrittenSize(c) != writerSizeBeforeStream || (stream.failure() == nil && state.CreatedSent)
	flushToolNameCarry(c, shouldFlushCarry, toolNameRestorer, processEvent)
	if stream.upstreamErrPayload != "" {
		MarkClaudeSafeguardError(c, "", http.StatusOK, []byte(stream.upstreamErrPayload), &usage)
	}
	return finalizeStream()
}

// Only transport interruptions before any usable output are replayable.
// Cancellation and local reader limits must keep their original error.
func replayableResponsesInterruption(failure *anthropicCompatStreamFailure) bool {
	return (failure.errType == "stream_incomplete" || failure.errType == "stream_read_error") &&
		!errors.Is(failure.err, context.Canceled) && !errors.Is(failure.err, context.DeadlineExceeded) &&
		!errors.Is(failure.err, errSSETransportLimit)
}

// A Messages relay may leave the connection open after its final usage
// snapshot. A stop reason without usage can still be followed by usage.
func responsesFinalDelta(event *apicompat.AnthropicStreamEvent) bool {
	return event.Type == "message_delta" && event.Delta != nil && event.Delta.StopReason != "" &&
		(event.Usage != nil || event.Delta.StopReason == "refusal")
}

// appendRawJSON appends a JSON fragment string to existing raw JSON.
func appendRawJSON(existing json.RawMessage, fragment string) json.RawMessage {
	// Anthropic initializes tool_use.input to {} in content_block_start, then
	// streams the actual input through input_json_delta events. Treat that empty
	// object as a placeholder instead of prefixing it to the streamed JSON.
	trimmed := bytes.TrimSpace(existing)
	emptyObject := len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' &&
		len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) == 0
	if len(existing) == 0 || emptyObject {
		return json.RawMessage(fragment)
	}
	out := make([]byte, len(existing)+len(fragment))
	copy(out, existing)
	copy(out[len(existing):], fragment)
	return json.RawMessage(out)
}

const anthropicResponsesEmptyMessage = "Upstream completed without visible text or a tool call"

type anthropicResponsesEmptyError struct {
	cause               error
	stopReason          string
	requestID           string
	outputTokens        int
	reasoningTokens     int
	outputItems         int
	clientOutputStarted bool
}

func (e *anthropicResponsesEmptyError) Unwrap() error { return e.cause }

func (e *anthropicResponsesEmptyError) Error() string {
	if e == nil {
		return anthropicResponsesEmptyMessage
	}
	if strings.TrimSpace(e.stopReason) != "" {
		return fmt.Sprintf("%s (stop_reason=%s)", anthropicResponsesEmptyMessage, e.stopReason)
	}
	return anthropicResponsesEmptyMessage
}

// A refusal without visible output must reach the request-error path even
// though the protocol converter now marks refusals incomplete.
func isAnthropicResponsesEmptyTerminal(resp *apicompat.ResponsesResponse, stopReason string) bool {
	if resp != nil && strings.TrimSpace(stopReason) == "refusal" {
		return !apicompat.ResponsesOutputsHaveVisibleProduct(resp.Output)
	}
	return isAnthropicResponsesEmptyCompletion(resp)
}

func isAnthropicResponsesEmptyCompletion(resp *apicompat.ResponsesResponse) bool {
	return resp != nil && resp.Status == "completed" && !apicompat.ResponsesOutputsHaveVisibleProduct(resp.Output)
}

const GatewayFailureReasonResponsesEmpty GatewayFailureReason = "responses_empty_completion"

func newAnthropicResponsesEmptyFailoverError(c *gin.Context, account *Account, upstreamRequestID, stopReason string) *UpstreamFailoverError {
	accountID := int64(0)
	accountName := ""
	platform := PlatformAnthropic
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		platform = account.Platform
	}
	msg := anthropicResponsesEmptyMessage
	if strings.TrimSpace(stopReason) != "" {
		msg = fmt.Sprintf("%s (stop_reason=%s)", anthropicResponsesEmptyMessage, stopReason)
	}
	setOpsUpstreamError(c, http.StatusBadGateway, msg, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           platform,
		AccountID:          accountID,
		AccountName:        accountName,
		UpstreamStatusCode: http.StatusBadGateway,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "failover",
		Message:            msg,
	})
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    "upstream_error",
			"code":    GatewayFailureReasonResponsesEmpty,
			"message": msg,
		},
	})
	headers := http.Header{}
	if strings.TrimSpace(upstreamRequestID) != "" {
		headers.Set("x-request-id", strings.TrimSpace(upstreamRequestID))
	}
	return &UpstreamFailoverError{
		StatusCode:             http.StatusBadGateway,
		ResponseBody:           body,
		ResponseHeaders:        headers,
		Reason:                 GatewayFailureReasonResponsesEmpty,
		Stage:                  GatewayFailureStageInference,
		RebindStickyOnSuccess:  true,
		RequestScopedTransient: true,
	}
}

var (
	maxResponsesPreVisibleBufferBytes  = 4 * 1024 * 1024
	maxResponsesPreVisibleBufferEvents = 16384
)

func estimateResponsesStreamEventBytes(evt apicompat.ResponsesStreamEvent) int {
	size := 256 + len(evt.Type) + len(evt.Delta) + len(evt.Text) + len(evt.Arguments)
	if evt.Item != nil {
		size += len(evt.Item.EncryptedContent) + len(evt.Item.Arguments) + len(evt.Item.Input)
		for _, s := range evt.Item.Summary {
			size += len(s.Text)
		}
		for _, p := range evt.Item.Content {
			size += len(p.Text) + len(p.Refusal)
		}
	}
	if evt.Part != nil {
		size += len(evt.Part.Text) + len(evt.Part.Refusal)
	}
	return size
}

// isVisibleOrTerminalResponsesEvent reports whether a Responses SSE event
// represents concrete visible output (non-whitespace text/refusal, tool call,
// web search, etc.) or a non-empty terminal frame that should flush
// buffered pre-visible events (response.created, reasoning items) to the client.
func isVisibleOrTerminalResponsesEvent(evt apicompat.ResponsesStreamEvent) bool {
	switch evt.Type {
	case "response.created",
		"response.in_progress",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_part.done",
		"response.content_part.added":
		return false
	case "response.output_item.added":
		if evt.Item == nil {
			return false
		}
		itemType := strings.TrimSpace(evt.Item.Type)
		return itemType != "" && itemType != "reasoning" && itemType != "message"
	case "response.output_text.delta", "response.refusal.delta":
		return strings.TrimSpace(evt.Delta) != ""
	case "response.output_text.done":
		return strings.TrimSpace(evt.Text) != ""
	case "response.content_part.done":
		if evt.Part == nil {
			return false
		}
		return strings.TrimSpace(evt.Part.Text) != "" || strings.TrimSpace(evt.Part.Refusal) != ""
	case "response.output_item.done":
		return evt.Item != nil && apicompat.ResponsesOutputsHaveVisibleProduct([]apicompat.ResponsesOutput{*evt.Item})
	default:
		return true
	}
}

func newAnthropicResponsesTimeoutFailoverError(c *gin.Context, account *Account, resp *http.Response, reason GatewayFailureReason, message string) *UpstreamFailoverError {
	accountID := int64(0)
	accountName := ""
	platform := PlatformAnthropic
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		platform = account.Platform
	}
	upstreamRequestID := ""
	if resp != nil {
		upstreamRequestID = strings.TrimSpace(resp.Header.Get("x-request-id"))
	}
	setOpsUpstreamError(c, http.StatusGatewayTimeout, message, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           platform,
		AccountID:          accountID,
		AccountName:        accountName,
		UpstreamStatusCode: http.StatusGatewayTimeout,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "failover",
		Message:            message,
	})
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    "server_error",
			"code":    string(reason),
			"message": message,
		},
	})
	headers := http.Header{}
	if upstreamRequestID != "" {
		headers.Set("x-request-id", upstreamRequestID)
	}
	return &UpstreamFailoverError{
		StatusCode:            http.StatusGatewayTimeout,
		Stage:                 GatewayFailureStageInference,
		Reason:                reason,
		RebindStickyOnSuccess: true,
		ResponseBody:          body,
		ResponseHeaders:       headers,
	}
}

const geminiModelTurnError = "Requests ending with a model turn are not supported."

// Some Messages relays wrap a Gemini HTTP 400 inside an HTTP 200 SSE error.
// Retrying the same conversation on another account cannot fix its final role.
func isGeminiModelTurnError(model, message string) bool {
	if !apicompat.IsGeminiMessagesModel(model) {
		return false
	}
	if raw, ok := strings.CutPrefix(message, "Upstream HTTP 400:"); ok {
		message = gjson.Get(raw, "error.message").String()
	}
	return strings.TrimSpace(message) == geminiModelTurnError
}

func writeGeminiModelTurnError(c *gin.Context, model string, state *apicompat.AnthropicEventToResponsesState, restorer *apicompat.ResponsesClientToolStreamRestorer) error {
	const code = "invalid_request_error"
	const message = geminiModelTurnError + " End the input with a user message or a matching tool result."
	setOpsUpstreamError(c, http.StatusBadRequest, geminiModelTurnError, "")
	StopOpenAICompactSSEKeepaliveCommitted(c)
	if !c.Writer.Written() {
		c.Header("Content-Type", "application/json; charset=utf-8")
		writeResponsesError(c, http.StatusBadRequest, code, message)
	} else {
		if state == nil { // A queue keepalive may have already committed the stream.
			state = apicompat.NewAnthropicEventToResponsesState()
			state.Model = model
			restorer = apicompat.NewResponsesClientToolStreamRestorer(apicompat.ResponsesClientToolMapping{})
		}
		MarkOpsStreamError(c, code, message, http.StatusBadRequest)
		writeAnthropicCompatResponsesStreamFailure(c, state, restorer, &anthropicCompatStreamFailure{errType: code, message: message})
	}
	return errors.New(message)
}

// writeResponsesError writes an error response in OpenAI Responses API format.
// When a slot-wait keepalive has already committed HTTP 200 text/event-stream
// headers, emit a protocol-compliant response.failed SSE frame.
func writeResponsesError(c *gin.Context, statusCode int, code, message string) {
	MarkResponseCommitted(c)
	if StopOpenAICompactSSEKeepaliveCommitted(c) || gatewaySSEStarted(c) {
		writePreOutputResponsesFailedSSE(c, statusCode, code, message)
		return
	}
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"code":    code,
			"message": message,
		},
	})
}

// mapUpstreamStatusCode maps upstream HTTP status codes to appropriate client-facing codes.
func mapUpstreamStatusCode(code int) int {
	if code >= 500 {
		return http.StatusBadGateway
	}
	return code
}

// mapCompatClientError maps a non-failover upstream error to the client-facing
// status and message for the Chat Completions and Responses compatibility
// entrypoints.
//
// Statuses that describe the caller's own request (400/404/413/422) keep their
// status and sanitized upstream message. Every other status - notably 410 Gone
// from a migrated upstream base URL - is an account/upstream-level condition:
// it is collapsed into a generic 502 so these entrypoints match /v1/messages
// and do not expose upstream migration hints.
func mapCompatClientError(statusCode int, upstreamMessage string) (int, string) {
	switch statusCode {
	case http.StatusBadRequest, http.StatusNotFound,
		http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return statusCode, upstreamMessage
	default:
		return http.StatusBadGateway, "Upstream request failed"
	}
}

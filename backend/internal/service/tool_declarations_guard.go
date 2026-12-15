package service

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// MaxGeminiFunctionDeclarations is the maximum number of function declarations
// accepted by Gemini/Antigravity upstreams in a single request.
const MaxGeminiFunctionDeclarations = 512

// isMissingThoughtSignatureError reports whether an upstream error body indicates
// a missing Gemini thought_signature on a historical functionCall part.
func isMissingThoughtSignatureError(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(body))
	if strings.Contains(lower, "missing a thought_signature") {
		return true
	}
	return strings.Contains(lower, "thought_signature") && strings.Contains(lower, "functioncall")
}

// stripGeminiVertexThinkingSignatureMarker removes our internal vertex-thought-v1:
// prefix from historical thinking block signatures so Gemini-backed Anthropic relays
// receive the raw Gemini thoughtSignature directly.
func stripGeminiVertexThinkingSignatureMarker(body []byte) ([]byte, bool) {
	if len(body) == 0 || !bytes.Contains(body, []byte(geminiVertexThinkingSignatureMarker)) {
		return body, false
	}
	messagesRes := gjson.GetBytes(body, "messages")
	if !messagesRes.Exists() || !messagesRes.IsArray() {
		return body, false
	}

	var rawMessages []json.RawMessage
	if err := json.Unmarshal([]byte(messagesRes.Raw), &rawMessages); err != nil {
		return body, false
	}

	changed := false
	for i, rawMsg := range rawMessages {
		if gjson.GetBytes(rawMsg, "role").String() != "assistant" {
			continue
		}
		contentRes := gjson.GetBytes(rawMsg, "content")
		if !contentRes.Exists() || !contentRes.IsArray() {
			continue
		}
		var rawBlocks []json.RawMessage
		if err := json.Unmarshal([]byte(contentRes.Raw), &rawBlocks); err != nil {
			continue
		}
		msgChanged := false
		for j, rawBlock := range rawBlocks {
			if gjson.GetBytes(rawBlock, "type").String() != "thinking" {
				continue
			}
			sig := gjson.GetBytes(rawBlock, "signature").String()
			if unmarked, ok := strings.CutPrefix(sig, geminiVertexThinkingSignatureMarker); ok {
				updated, err := sjson.SetBytes(rawBlock, "signature", strings.TrimSpace(unmarked))
				if err == nil {
					rawBlocks[j] = updated
					msgChanged = true
				}
			}
		}
		if msgChanged {
			encodedBlocks, err := json.Marshal(rawBlocks)
			if err != nil {
				continue
			}
			updatedMsg, err := sjson.SetRawBytes(rawMsg, "content", encodedBlocks)
			if err != nil {
				continue
			}
			rawMessages[i] = updatedMsg
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	encodedMessages, err := json.Marshal(rawMessages)
	if err != nil {
		return body, false
	}
	repaired, err := sjson.SetRawBytes(body, "messages", encodedMessages)
	if err != nil {
		return body, false
	}
	return repaired, true
}

// repairClaudeUnsignedToolUseThoughtSignatures reactively repairs Claude Messages
// history after an upstream rejects a request with missing thought_signature.
// For any assistant message containing tool_use blocks without a preceding signed
// thinking block, it strips any internal vertex-thought-v1: marker and injects an
// empty thinking block carrying Gemini's skip_thought_signature_validator sentinel
// immediately before the first unsigned tool_use block in that segment.
func repairClaudeUnsignedToolUseThoughtSignatures(body []byte) ([]byte, int, bool) {
	if len(body) == 0 || !bytes.Contains(body, []byte("tool_use")) {
		return body, 0, false
	}
	messagesRes := gjson.GetBytes(body, "messages")
	if !messagesRes.Exists() || !messagesRes.IsArray() {
		return body, 0, false
	}

	var rawMessages []json.RawMessage
	if err := json.Unmarshal([]byte(messagesRes.Raw), &rawMessages); err != nil {
		return body, 0, false
	}

	dummyBlock := json.RawMessage(`{"type":"thinking","thinking":"","signature":"` + geminiDummyThoughtSignature + `"}`)
	repairedCount := 0
	changed := false

	for i, rawMsg := range rawMessages {
		if gjson.GetBytes(rawMsg, "role").String() != "assistant" {
			continue
		}
		contentRes := gjson.GetBytes(rawMsg, "content")
		if !contentRes.Exists() || !contentRes.IsArray() {
			continue
		}
		var rawBlocks []json.RawMessage
		if err := json.Unmarshal([]byte(contentRes.Raw), &rawBlocks); err != nil {
			continue
		}

		msgChanged := false
		hasSignedThinking := false
		sawToolUseInSegment := false
		outBlocks := make([]json.RawMessage, 0, len(rawBlocks)+1)

		for idx, rawBlock := range rawBlocks {
			bt := gjson.GetBytes(rawBlock, "type").String()
			switch bt {
			case "thinking":
				sig := strings.TrimSpace(gjson.GetBytes(rawBlock, "signature").String())
				if unmarked, ok := strings.CutPrefix(sig, geminiVertexThinkingSignatureMarker); ok {
					sig = strings.TrimSpace(unmarked)
					if updated, err := sjson.SetBytes(rawBlock, "signature", sig); err == nil {
						rawBlock = updated
						msgChanged = true
					}
				}
				thinkingText := gjson.GetBytes(rawBlock, "thinking").String()
				if sig == "" && strings.TrimSpace(thinkingText) == "" {
					// If an empty unsigned thinking block precedes a tool_use in this message,
					// fill its signature in-place rather than inserting a duplicate empty block.
					hasFollowingToolUse := false
					for _, nextRaw := range rawBlocks[idx+1:] {
						nextType := gjson.GetBytes(nextRaw, "type").String()
						if nextType == "tool_use" {
							hasFollowingToolUse = true
							break
						}
						if nextType == "thinking" {
							break
						}
					}
					if hasFollowingToolUse {
						if updated, err := sjson.SetBytes(rawBlock, "signature", geminiDummyThoughtSignature); err == nil {
							rawBlock = updated
							sig = geminiDummyThoughtSignature
							repairedCount++
							msgChanged = true
						}
					}
				}
				if sig != "" && !(sig == geminiDummyThoughtSignature && strings.TrimSpace(thinkingText) != "") {
					hasSignedThinking = true
					sawToolUseInSegment = false
				}
				outBlocks = append(outBlocks, rawBlock)
			case "tool_use":
				if !hasSignedThinking {
					outBlocks = append(outBlocks, dummyBlock)
					hasSignedThinking = true
					repairedCount++
					msgChanged = true
				}
				sawToolUseInSegment = true
				outBlocks = append(outBlocks, rawBlock)
			case "text":
				if sawToolUseInSegment && strings.TrimSpace(gjson.GetBytes(rawBlock, "text").String()) != "" {
					hasSignedThinking = false
					sawToolUseInSegment = false
				}
				outBlocks = append(outBlocks, rawBlock)
			default:
				outBlocks = append(outBlocks, rawBlock)
			}
		}

		if msgChanged {
			encodedBlocks, err := json.Marshal(outBlocks)
			if err != nil {
				continue
			}
			updatedMsg, err := sjson.SetRawBytes(rawMsg, "content", encodedBlocks)
			if err != nil {
				continue
			}
			rawMessages[i] = updatedMsg
			changed = true
		}
	}

	if !changed {
		return body, 0, false
	}
	encodedMessages, err := json.Marshal(rawMessages)
	if err != nil {
		return body, 0, false
	}
	repaired, err := sjson.SetRawBytes(body, "messages", encodedMessages)
	if err != nil {
		return body, 0, false
	}
	return repaired, repairedCount, true
}

// isTooManyFunctionDeclarationsError reports whether an upstream error body
// indicates the request exceeded Gemini's 512 function_declarations limit.
func isTooManyFunctionDeclarationsError(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(body))
	if strings.Contains(lower, "at most 512 function declarations") {
		return true
	}
	return strings.Contains(lower, "function_declarations") && strings.Contains(lower, "512")
}

func isNonFunctionClaudeTool(tm map[string]any) bool {
	toolType, _ := tm["type"].(string)
	toolType = strings.TrimSpace(toolType)
	if strings.HasPrefix(toolType, "web_search") ||
		toolType == "google_search" ||
		strings.HasPrefix(toolType, "code_execution") ||
		strings.HasPrefix(toolType, "web_fetch") ||
		strings.HasPrefix(toolType, "tool_search") {
		return true
	}
	return extractClaudeToolName(tm) == ""
}

func extractClaudeToolName(tm map[string]any) string {
	if name, ok := tm["name"].(string); ok {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			return trimmed
		}
	}
	if custom, ok := tm["custom"].(map[string]any); ok {
		if name, ok := custom["name"].(string); ok {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func isClaudeToolDeferred(tm map[string]any) bool {
	if d, ok := tm["defer_loading"].(bool); ok && d {
		return true
	}
	if custom, ok := tm["custom"].(map[string]any); ok {
		if d, ok := custom["defer_loading"].(bool); ok && d {
			return true
		}
	}
	return false
}

func extractToolChoiceForcedName(toolChoice any) string {
	tc, ok := toolChoice.(map[string]any)
	if !ok {
		return ""
	}
	if t, ok := tc["type"].(string); ok && t != "" && t != "tool" {
		return ""
	}
	if name, ok := tc["name"].(string); ok {
		return strings.TrimSpace(name)
	}
	return ""
}

func collectRevealedAndHistoricalToolNames(messages any) map[string]bool {
	refs := make(map[string]bool)
	msgs, ok := messages.([]any)
	if !ok {
		return refs
	}

	recordToolReference := func(bm map[string]any) {
		if tn, ok := bm["tool_name"].(string); ok {
			if trimmed := strings.TrimSpace(tn); trimmed != "" {
				refs[trimmed] = true
			}
		}
		if n, ok := bm["name"].(string); ok {
			if trimmed := strings.TrimSpace(n); trimmed != "" {
				refs[trimmed] = true
			}
		}
	}

	for _, msg := range msgs {
		mm, ok := msg.(map[string]any)
		if !ok {
			continue
		}
		content, ok := mm["content"].([]any)
		if !ok {
			continue
		}
		for _, rawBlock := range content {
			bm, ok := rawBlock.(map[string]any)
			if !ok {
				continue
			}
			blockType, _ := bm["type"].(string)
			switch blockType {
			case "tool_use":
				if name, ok := bm["name"].(string); ok {
					if trimmed := strings.TrimSpace(name); trimmed != "" {
						refs[trimmed] = true
					}
				}
			case "tool_reference":
				recordToolReference(bm)
			case "tool_result":
				nested, ok := bm["content"].([]any)
				if !ok {
					continue
				}
				for _, rawNested := range nested {
					nbm, ok := rawNested.(map[string]any)
					if !ok {
						continue
					}
					nestedType, _ := nbm["type"].(string)
					switch nestedType {
					case "tool_reference":
						recordToolReference(nbm)
					case "tool_use":
						if name, ok := nbm["name"].(string); ok {
							if trimmed := strings.TrimSpace(name); trimmed != "" {
								refs[trimmed] = true
							}
						}
					}
				}
			}
		}
	}
	return refs
}

// filterAndCapClaudeTools losslessly drops unrevealed defer_loading function tools,
// deduplicates function tools by name (first wins), and deterministically caps
// remaining function tools to maxDecls while preserving non-function tools and
// original relative ordering among kept tools.
func filterAndCapClaudeTools(tools []any, messages any, toolChoice any, maxDecls int) (kept []any, truncated int) {
	if len(tools) == 0 {
		return tools, 0
	}

	forcedName := extractToolChoiceForcedName(toolChoice)
	referencedNames := collectRevealedAndHistoricalToolNames(messages)

	type keptEntry struct {
		tool   any
		isFunc bool
		name   string
	}

	entries := make([]keptEntry, 0, len(tools))
	funcIndices := make([]int, 0, len(tools))
	seenNames := make(map[string]struct{}, len(tools))

	for _, tool := range tools {
		tm, ok := tool.(map[string]any)
		if !ok || tm == nil || isNonFunctionClaudeTool(tm) {
			entries = append(entries, keptEntry{tool: tool, isFunc: false})
			continue
		}

		name := extractClaudeToolName(tm)
		if isClaudeToolDeferred(tm) && name != forcedName && !referencedNames[name] {
			continue
		}
		if _, exists := seenNames[name]; exists {
			continue
		}
		seenNames[name] = struct{}{}

		funcIndices = append(funcIndices, len(entries))
		entries = append(entries, keptEntry{tool: tool, isFunc: true, name: name})
	}

	if maxDecls <= 0 || len(funcIndices) <= maxDecls {
		out := make([]any, 0, len(entries))
		for _, e := range entries {
			out = append(out, e.tool)
		}
		return out, 0
	}

	type candidate struct {
		entryIdx int
		name     string
		tier     int
	}

	candidates := make([]candidate, len(funcIndices))
	for i, entryIdx := range funcIndices {
		name := entries[entryIdx].name
		var tier int
		switch {
		case forcedName != "" && name == forcedName:
			tier = 0
		case referencedNames[name]:
			tier = 1
		case !strings.HasPrefix(name, "mcp__"):
			tier = 2
		default:
			tier = 3
		}
		candidates[i] = candidate{entryIdx: entryIdx, name: name, tier: tier}
	}

	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.tier == 3 && a.name != b.name {
			return a.name < b.name
		}
		return a.entryIdx < b.entryIdx
	})

	keepEntry := make([]bool, len(entries))
	for i := 0; i < maxDecls; i++ {
		keepEntry[candidates[i].entryIdx] = true
	}

	out := make([]any, 0, len(entries)-(len(funcIndices)-maxDecls))
	for i, e := range entries {
		if !e.isFunc || keepEntry[i] {
			out = append(out, e.tool)
		}
	}
	return out, len(funcIndices) - maxDecls
}

// pruneClaudeRequestBodyTools prunes and caps payload["tools"] in a Claude JSON
// request body to at most maxDecls function declarations while preserving raw
// JSON bytes of all other top-level fields (messages, system, metadata, etc.).
func pruneClaudeRequestBodyTools(body []byte, maxDecls int) (pruned []byte, truncated int, changed bool) {
	if len(body) == 0 {
		return body, 0, false
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawFields); err != nil || len(rawFields) == 0 {
		return body, 0, false
	}
	toolsRaw, ok := rawFields["tools"]
	if !ok || len(bytes.TrimSpace(toolsRaw)) == 0 {
		return body, 0, false
	}

	decodePreserveNumbers := func(data []byte, dst any) error {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		return dec.Decode(dst)
	}

	var rawTools []any
	if err := decodePreserveNumbers(toolsRaw, &rawTools); err != nil || len(rawTools) == 0 {
		return body, 0, false
	}
	var messages any
	if msgRaw, ok := rawFields["messages"]; ok && len(bytes.TrimSpace(msgRaw)) > 0 {
		_ = decodePreserveNumbers(msgRaw, &messages)
	}
	var toolChoice any
	if tcRaw, ok := rawFields["tool_choice"]; ok && len(bytes.TrimSpace(tcRaw)) > 0 {
		_ = decodePreserveNumbers(tcRaw, &toolChoice)
	}

	kept, truncated := filterAndCapClaudeTools(rawTools, messages, toolChoice, maxDecls)
	if len(kept) == len(rawTools) && truncated == 0 {
		return body, 0, false
	}

	var keptBuf bytes.Buffer
	keptEnc := json.NewEncoder(&keptBuf)
	keptEnc.SetEscapeHTML(false)
	if err := keptEnc.Encode(kept); err != nil {
		return body, 0, false
	}
	rawFields["tools"] = json.RawMessage(bytes.TrimRight(keptBuf.Bytes(), "\n"))

	var outBuf bytes.Buffer
	outEnc := json.NewEncoder(&outBuf)
	outEnc.SetEscapeHTML(false)
	if err := outEnc.Encode(rawFields); err != nil {
		return body, 0, false
	}
	return bytes.TrimRight(outBuf.Bytes(), "\n"), truncated, true
}

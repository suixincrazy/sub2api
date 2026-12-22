package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnthropicEventToResponses_EmptyMessageIDFallsBackToGeneratedID(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	events := AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type: "message_start",
		Message: &AnthropicResponse{
			ID:    "",
			Model: "gemini-4-neon-cc-format",
		},
	}, state)

	require.Len(t, events, 1)
	require.Equal(t, "response.created", events[0].Type)
	require.NotEmpty(t, state.ResponseID)
	require.Equal(t, state.ResponseID, events[0].Response.ID)
}

func TestFinalizeAnthropicResponsesStream_FlushesUnclosedFunctionCallArgs(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	idx := 0
	AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type: "message_start",
		Message: &AnthropicResponse{
			ID:    "msg_unclosed_fc",
			Model: "gemini-4-neon-cc-format",
		},
	}, state)
	AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type:  "content_block_start",
		Index: &idx,
		ContentBlock: &AnthropicContentBlock{
			Type:  "tool_use",
			ID:    "toolu_1",
			Name:  "exec_command",
			Input: json.RawMessage(`{"cmd":"ls"}`),
		},
	}, state)

	// Upstream closes without emitting content_block_stop.
	events := FinalizeAnthropicResponsesStream(state)
	var sawDelta, sawDone, sawItemDone bool
	for _, evt := range events {
		switch evt.Type {
		case "response.function_call_arguments.delta":
			sawDelta = true
			require.Equal(t, `{"cmd":"ls"}`, evt.Delta)
		case "response.function_call_arguments.done":
			sawDone = true
			require.Equal(t, `{"cmd":"ls"}`, evt.Arguments)
		case "response.output_item.done":
			sawItemDone = true
			require.NotNil(t, evt.Item)
			require.Equal(t, `{"cmd":"ls"}`, evt.Item.Arguments)
		}
	}
	require.True(t, sawDelta, "expected function_call_arguments.delta on unclosed flush")
	require.True(t, sawDone, "expected function_call_arguments.done on unclosed flush")
	require.True(t, sawItemDone, "expected output_item.done on unclosed flush")
}

func TestResponsesToAnthropicRequest_InvalidFunctionCallArgumentsFallsBackToEmptyObject(t *testing.T) {
	req := &ResponsesRequest{
		Model: "gemini-4-neon-cc-format",
		Input: json.RawMessage(`[
			{"type":"message","role":"user","content":"run"},
			{"type":"function_call","call_id":"call_bad","name":"shell","arguments":"not valid json"},
			{"type":"function_call_output","call_id":"call_bad","output":"ok"}
		]`),
	}
	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 3)

	var blocks []AnthropicContentBlock
	require.NoError(t, json.Unmarshal(out.Messages[1].Content, &blocks))
	require.Len(t, blocks, 1)
	require.Equal(t, "tool_use", blocks[0].Type)
	require.JSONEq(t, "{}", string(blocks[0].Input))
}

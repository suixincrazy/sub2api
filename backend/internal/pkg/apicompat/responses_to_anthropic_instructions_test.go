package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesToAnthropicRequest_Instructions(t *testing.T) {
	t.Run("instructions_becomes_system", func(t *testing.T) {
		req := &ResponsesRequest{
			Model:        "claude-sonnet-4-20250514",
			Instructions: "You are a helpful assistant.",
			Input:        json.RawMessage(`[{"role":"user","content":"hello"}]`),
		}

		result, err := ResponsesToAnthropicRequest(req)
		require.NoError(t, err)

		var system string
		require.NoError(t, json.Unmarshal(result.System, &system))
		assert.Equal(t, "You are a helpful assistant.", system)
		assert.NotEmpty(t, result.Messages)
	})

	t.Run("empty_instructions_no_system", func(t *testing.T) {
		req := &ResponsesRequest{
			Model: "claude-sonnet-4-20250514",
			Input: json.RawMessage(`[{"role":"user","content":"hello"}]`),
		}

		result, err := ResponsesToAnthropicRequest(req)
		require.NoError(t, err)
		assert.Nil(t, result.System)
	})

	t.Run("instructions_and_system_item_concatenated", func(t *testing.T) {
		req := &ResponsesRequest{
			Model:        "claude-sonnet-4-20250514",
			Instructions: "Top-level instruction.",
			Input: json.RawMessage(`[
				{"role":"system","content":"Input-level system prompt."},
				{"role":"user","content":"hello"}
			]`),
		}

		result, err := ResponsesToAnthropicRequest(req)
		require.NoError(t, err)

		var system string
		require.NoError(t, json.Unmarshal(result.System, &system))
		assert.Contains(t, system, "Top-level instruction.")
		assert.Contains(t, system, "Input-level system prompt.")
	})

	t.Run("instructions_with_string_input", func(t *testing.T) {
		req := &ResponsesRequest{
			Model:        "claude-sonnet-4-20250514",
			Instructions: "Be concise.",
			Input:        json.RawMessage(`"What is Go?"`),
		}

		result, err := ResponsesToAnthropicRequest(req)
		require.NoError(t, err)

		var system string
		require.NoError(t, json.Unmarshal(result.System, &system))
		assert.Equal(t, "Be concise.", system)
		require.Len(t, result.Messages, 1)
		assert.Equal(t, "user", result.Messages[0].Role)
	})
}

func TestConvertResponsesInputToAnthropic_DeveloperRole(t *testing.T) {
	t.Run("developer_becomes_system", func(t *testing.T) {
		input := `[
			{"role":"developer","content":[{"type":"input_text","text":"You are a code reviewer."}]},
			{"role":"user","content":"review this code"}
		]`

		system, messages, err := convertResponsesInputToAnthropic("", json.RawMessage(input), "")
		require.NoError(t, err)

		var systemText string
		require.NoError(t, json.Unmarshal(system, &systemText))
		assert.Equal(t, "You are a code reviewer.", systemText)

		require.Len(t, messages, 1)
		assert.Equal(t, "user", messages[0].Role)
	})

	t.Run("developer_does_not_become_user", func(t *testing.T) {
		input := `[
			{"role":"developer","content":[{"type":"input_text","text":"System prompt."}]},
			{"role":"user","content":"hi"}
		]`

		_, messages, err := convertResponsesInputToAnthropic("", json.RawMessage(input), "")
		require.NoError(t, err)

		for _, m := range messages {
			if m.Role == "user" {
				var s string
				if json.Unmarshal(m.Content, &s) == nil {
					assert.NotContains(t, s, "System prompt.")
				}
			}
		}
	})

	t.Run("instructions_and_developer_concatenated_in_order", func(t *testing.T) {
		input := `[
			{"role":"developer","content":"Extra context."},
			{"role":"user","content":"hello"}
		]`

		system, _, err := convertResponsesInputToAnthropic("Main instruction.", json.RawMessage(input), "")
		require.NoError(t, err)

		var systemText string
		require.NoError(t, json.Unmarshal(system, &systemText))
		assert.Equal(t, "Main instruction.\n\nExtra context.", systemText)
	})

	t.Run("mid_conversation_developer_stays_in_messages_and_preserves_system_prefix", func(t *testing.T) {
		input := `[
			{"role":"developer","content":[{"type":"input_text","text":"Static leading rules."}]},
			{"role":"user","content":[{"type":"input_text","text":"run build"}]},
			{"role":"assistant","content":[{"type":"output_text","text":"started build"}]},
			{"role":"developer","content":[{"type":"input_text","text":"<command_sessions>running 1001</command_sessions>"}]}
		]`

		system, messages, err := convertResponsesInputToAnthropic("Top instructions.", json.RawMessage(input), "")
		require.NoError(t, err)

		var systemText string
		require.NoError(t, json.Unmarshal(system, &systemText))
		assert.Equal(t, "Top instructions.\n\nStatic leading rules.", systemText)
		assert.NotContains(t, systemText, "<command_sessions>")

		require.Len(t, messages, 3)
		assert.Equal(t, "user", messages[0].Role)
		assert.Equal(t, "assistant", messages[1].Role)
		assert.Equal(t, "user", messages[2].Role)
		assert.True(t, containsAnthropicText(messages[2].Content, "<command_sessions>running 1001</command_sessions>"))
	})

	t.Run("mid_conversation_developer_between_tool_call_and_output_stays_out_of_system", func(t *testing.T) {
		input := `[
			{"role":"developer","content":[{"type":"input_text","text":"Leading policy."}]},
			{"role":"user","content":[{"type":"input_text","text":"do it"}]},
			{"type":"function_call","call_id":"call_A","name":"exec","arguments":"{}"},
			{"role":"developer","content":[{"type":"input_text","text":"<heartbeat_instructions>check status</heartbeat_instructions>"}]},
			{"type":"function_call_output","call_id":"call_A","output":"ok"}
		]`

		system, messages, err := convertResponsesInputToAnthropic("Base.", json.RawMessage(input), "")
		require.NoError(t, err)

		var systemText string
		require.NoError(t, json.Unmarshal(system, &systemText))
		assert.Equal(t, "Base.\n\nLeading policy.", systemText)
		assert.NotContains(t, systemText, "heartbeat_instructions")

		assertAnthropicPairing(t, messages)
		var foundNotice bool
		for _, m := range messages {
			if m.Role == "user" && containsAnthropicText(m.Content, "heartbeat_instructions") {
				foundNotice = true
			}
		}
		assert.True(t, foundNotice, "mid-conversation developer notice should be preserved in user messages")
	})

	t.Run("mid_conversation_developer_filters_blank_text_and_keeps_output_text", func(t *testing.T) {
		input := `[
			{"role":"user","content":"start"},
			{"role":"assistant","content":"working"},
			{"role":"developer","content":[{"type":"input_text","text":"   \n\t  "}]},
			{"role":"system","content":[{"type":"input_text","text":"  "},{"type":"output_text","text":"notice A"}]},
			{"role":"user","content":"continue"}
		]`

		system, messages, err := convertResponsesInputToAnthropic("Base.", json.RawMessage(input), "")
		require.NoError(t, err)

		var systemText string
		require.NoError(t, json.Unmarshal(system, &systemText))
		assert.Equal(t, "Base.", systemText)

		require.Len(t, messages, 3)
		assert.Equal(t, "user", messages[2].Role)
		blocks := parseContentBlocks(messages[2].Content)
		require.Len(t, blocks, 2)
		assert.Equal(t, "notice A", blocks[0].Text)
		assert.Equal(t, "continue", blocks[1].Text)
	})
}

func containsAnthropicText(raw json.RawMessage, needle string) bool {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return len(needle) > 0 && containsAnthropicSubstring(s, needle)
	}
	var blocks []AnthropicContentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		for _, b := range blocks {
			if b.Type == "text" && containsAnthropicSubstring(b.Text, needle) {
				return true
			}
		}
	}
	return false
}

func containsAnthropicSubstring(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResponsesToAnthropicRequest_AgentMessagePreservesEncryptedContent(t *testing.T) {
	req := &ResponsesRequest{
		Model: "claude-opus-5-5",
		Input: json.RawMessage(`[
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"system prompt"}]},
			{"type":"agent_message","id":"amsg_1","author":"/root","recipient":"/root/alpha_task","content":[
				{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/alpha_task\nSender: /root\nPayload:\n"},
				{"type":"encrypted_content","encrypted_content":"Inspect internal/pkg/apicompat and report findings."}
			]},
			{"type":"agent_message","id":"amsg_2","author":"/root/alpha_task","recipient":"/root","content":[
				{"type":"input_text","text":"Message Type: FINAL_ANSWER\nSender: /root/alpha_task\nPayload:\n"},
				{"type":"encrypted_content","encrypted_content":"All checks passed."}
			]}
		]`),
	}

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.NotEmpty(t, out.System)
	require.Len(t, out.Messages, 1, "consecutive agent_message items should merge into one user turn")
	require.Equal(t, "user", out.Messages[0].Role)

	blocks := parseContentBlocks(out.Messages[0].Content)
	require.Len(t, blocks, 2)
	require.Equal(t, "Message Type: NEW_TASK\nTask name: /root/alpha_task\nSender: /root\nPayload:\nInspect internal/pkg/apicompat and report findings.", blocks[0].Text)
	require.Equal(t, "Message Type: FINAL_ANSWER\nSender: /root/alpha_task\nPayload:\nAll checks passed.", blocks[1].Text)
}

func TestResponsesToAnthropicRequest_AgentMessageLabelsOpaqueCiphertext(t *testing.T) {
	cipher := "gAAAAABrKR_opaque_fernet_ciphertext_token_1234567890abcdef"
	req := &ResponsesRequest{
		Model: "claude-opus-5-5",
		Input: json.RawMessage(`[
			{"type":"agent_message","author":"/root","recipient":"/root/child","content":[
				{"type":"input_text","text":"Message Type: NEW_TASK\nPayload:\n"},
				{"type":"encrypted_content","encrypted_content":"` + cipher + `"}
			]}
		]`),
	}

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	require.Equal(t, "user", out.Messages[0].Role)

	var text string
	require.NoError(t, json.Unmarshal(out.Messages[0].Content, &text))
	require.Contains(t, text, "[Encrypted agent payload preserved as opaque text for portable history; plaintext is unavailable. Ask the sender for a plaintext resend if needed.]\n"+cipher)
}

func TestResponsesToAnthropicRequest_AgentMessageWithAssistantRoleDoesNotFlipSeenModelOutput(t *testing.T) {
	req := &ResponsesRequest{
		Model: "claude-opus-5-5",
		Input: json.RawMessage(`[
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"base developer instruction"}]},
			{"type":"agent_message","role":"assistant","author":"/root","recipient":"/root/child","content":[
				{"type":"encrypted_content","encrypted_content":"Do the task."}
			]}
		]`),
	}

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Contains(t, string(out.System), "base developer instruction")
	require.Len(t, out.Messages, 1)
	require.Equal(t, "user", out.Messages[0].Role)
	var text string
	require.NoError(t, json.Unmarshal(out.Messages[0].Content, &text))
	require.Equal(t, "Do the task.", text)
}

func TestResponsesToAnthropicRequest_AgentMessageSkipsEmptyAndWhitespaceOnly(t *testing.T) {
	req := &ResponsesRequest{
		Model: "claude-opus-5-5",
		Input: json.RawMessage(`[
			{"type":"agent_message","author":"/root","recipient":"/root/a","content":[]},
			{"type":"agent_message","author":"/root","recipient":"/root/a"},
			{"type":"agent_message","author":"/root","recipient":"/root/a","content":[{"type":"encrypted_content","encrypted_content":"   \n\t  "}]},
			{"type":"agent_message","author":"/root","recipient":"/root/a","content":[{"type":"input_image","image_url":"data:image/png;base64,AA=="}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"actual question"}]}
		]`),
	}

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	require.Equal(t, "user", out.Messages[0].Role)
	blocks := parseContentBlocks(out.Messages[0].Content)
	require.Len(t, blocks, 1)
	require.Equal(t, "actual question", blocks[0].Text)
}

func TestResponsesToAnthropicRequest_AgentMessageInterleavedWithToolCalls(t *testing.T) {
	req := &ResponsesRequest{
		Model: "claude-opus-5-5",
		Input: json.RawMessage(`[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"start"}]},
			{"type":"function_call","call_id":"call_spawn","name":"collaboration__spawn_agent","arguments":"{\"task_name\":\"worker\",\"message\":\"check logs\"}"},
			{"type":"function_call_output","call_id":"call_spawn","output":"{\"agent_id\":\"/root/worker\"}"},
			{"type":"agent_message","author":"/root/worker","recipient":"/root","content":[
				{"type":"input_text","text":"Message Type: MESSAGE\nPayload:\n"},
				{"type":"encrypted_content","encrypted_content":"found 2 errors"}
			]}
		]`),
	}

	out, err := ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	require.Len(t, out.Messages, 3)
	require.Equal(t, "user", out.Messages[0].Role)
	require.Equal(t, "assistant", out.Messages[1].Role)
	require.Equal(t, "user", out.Messages[2].Role)

	blocks := parseContentBlocks(out.Messages[2].Content)
	require.Len(t, blocks, 2)
	require.Equal(t, "tool_result", blocks[0].Type)
	require.Equal(t, "text", blocks[1].Type)
	require.True(t, strings.Contains(blocks[1].Text, "found 2 errors"))
}

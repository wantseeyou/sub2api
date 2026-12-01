package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestGeminiOpenAICodexSystemIdentity 验证两种 OpenAI 入口只中和 Codex 系统身份，保留规则、用户文本和工具说明。
func TestGeminiOpenAICodexSystemIdentity(t *testing.T) {
	const neutral = "You are an AI agent."
	const rest = "\n\n# Rules\n  Keep GPT-5 references and all workspace/tool instructions.\n\n" + codexDesktopIdentityContext
	const neutralRest = "\n\n# Rules\n  Keep GPT-5 references and all workspace/tool instructions.\n\n" + neutralDesktopIdentityContext
	cases := []struct {
		name     string // 用例名称。
		identity string // 客户端系统块开头。
		want     string // 发给 Gemini 的系统块开头。
	}{
		{"CLI minimal", "You are a coding agent running in the Codex CLI.", neutral},
		{"CLI fallback", "You are a coding agent running in the Codex CLI, a terminal-based coding assistant.", neutral},
		{"versionless catalog", "You are Codex, a coding agent.", neutral},
		{"GPT catalog", "You are Codex, an agent based on GPT-5.", neutral},
		{"separate personality", "As Codex, you are an excellent communicator.", "As an AI agent, you are an excellent communicator."},
		{"ordinary system", "You are a helpful assistant.", "You are a helpful assistant."},
		{"quoted example", "Example:\nYou are Codex, a coding agent.", "Example:\nYou are Codex, a coding agent."},
		{"non-Codex identity", "You are Claude Code, Anthropic's official CLI for Claude.", "You are Claude Code, Anthropic's official CLI for Claude."},
		{"not a separate sentence", "You are Codex, a coding agent.example", "You are Codex, a coding agent.example"},
	}
	for _, protocol := range []string{"responses", "chat/completions"} {
		for _, tc := range cases {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				svc, upstream, account := newGeminiResponsesFixture(http.StatusOK, `{"candidates":[{"content":{"parts":[{"text":"hello"}]},"finishReason":"STOP"}]}`)
				// 公开别名不必以 gemini 开头；兼容策略由已经选中的 Gemini 路径确定。
				account.Credentials["model_mapping"] = map[string]any{"team-google": "gemini-4-neon-low"}
				request := map[string]any{"model": "team-google"}
				function := map[string]any{"name": "echo", "description": tc.identity, "parameters": map[string]any{"type": "object"}}
				if protocol == "responses" {
					request["instructions"] = tc.identity + rest
					request["input"] = tc.identity
					function["type"] = "function"
					request["tools"] = []any{function}
				} else {
					request["messages"] = []any{map[string]any{"role": "system", "content": tc.identity + rest}, map[string]any{"role": "user", "content": tc.identity}}
					request["tools"] = []any{map[string]any{"type": "function", "function": function}}
				}
				body, err := json.Marshal(request)
				require.NoError(t, err)
				originalBody := string(body)
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+protocol, body)
				if protocol == "responses" {
					_, err = svc.ForwardAsResponses(context.Background(), c, account, body)
				} else {
					_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body)
				}
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, recorder.Code)
				sent, err := io.ReadAll(upstream.lastReq.Body)
				require.NoError(t, err)
				want := tc.want + neutralRest + "\n\n" + antigravity.CodexIdentityIsolationInstruction
				require.Equal(t, want, gjson.GetBytes(sent, "systemInstruction.parts.0.text").String())
				require.Equal(t, tc.identity, gjson.GetBytes(sent, "contents.0.parts.0.text").String())
				require.Equal(t, tc.identity, gjson.GetBytes(sent, "tools.0.functionDeclarations.0.description").String())
				require.Equal(t, originalBody, string(body))
			})
		}
	}
}

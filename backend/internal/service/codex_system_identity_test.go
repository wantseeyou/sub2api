package service

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestNonOpenAICodexIdentityOwnership 验证已知 GPT 不受接入平台影响，非 GPT 和未知模型仍隔离身份。
func TestNonOpenAICodexIdentityOwnership(t *testing.T) {
	cases := []struct {
		name     string // 模型或账号归属场景。
		platform string // 账号平台，可为空表示未提供账号。
		model    string // 最终目标模型。
		want     bool   // 是否中和系统身份。
	}{
		{"GPT", PlatformOpenAI, "gpt-6.2-sol", false},
		{"GPT Astra", PlatformOpenAI, "gpt-6-astra", false},
		{"GPT Sol", PlatformOpenAI, "gpt-6.1-sol", false},
		{"GPT via aggregator", PlatformOpenCodeGo, "openai/gpt-5.5", false},
		{"GPT despite account label", PlatformGrok, "gpt-5.4", false},
		{"o series", PlatformOpenAI, "o4-mini", false},
		{"Codex", PlatformOpenAI, "codex-auto-review", false},
		{"Gemini relay", PlatformOpenAI, "gemini-4-neon-low", true},
		{"Claude relay", PlatformOpenAI, "anthropic/claude-sonnet-4-6", true},
		{"Grok relay", PlatformOpenAI, "xai/grok-4.5", true},
		{"Kimi bare model", PlatformOpenAI, "k3.1-pro", true},
		{"Qwen relay", PlatformOpenAI, "qwen3-coder", true},
		{"DeepSeek relay", PlatformOpenAI, "deepseek-v4-pro", true},
		{"GLM relay", PlatformOpenAI, "glm-5", true},
		{"MiniMax relay", PlatformOpenAI, "MiniMax-M2.7", true},
		{"unknown relay", PlatformOpenAI, "team-private", true},
		{"unknown OpenCode", PlatformOpenCodeGo, "team-private", true},
		{"unknown Cline", PlatformCline, "team-private", true},
		{"unknown CommandCode", PlatformCommandCode, "team-private", true},
		{"unknown future platform", "future-platform", "team-private", true},
		{"unselected unknown", "", "team-private", true},
		{"unselected GPT", "", "gpt-6.2-sol", false},
		{"known unselected model", "", "gemini-4-carbon-high", true},
		{"empty target", PlatformGemini, "", true},
	}
	for _, platform := range []string{PlatformGemini, PlatformAnthropic, PlatformAntigravity, PlatformGrok, PlatformKimi, PlatformZhipu, PlatformDeepseek, PlatformMiniMax, PlatformTypeSafe} {
		cases = append(cases, struct {
			name     string // 模型或账号归属场景。
			platform string // 账号平台。
			model    string // 最终目标模型。
			want     bool   // 是否中和。
		}{"single vendor alias " + platform, platform, "team-private", true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var account *Account
			if tc.platform != "" {
				account = &Account{Platform: tc.platform, Type: AccountTypeAPIKey}
			}
			require.Equal(t, tc.want, shouldNeutralizeCodexIdentity(account, tc.model))
		})
	}
}

// TestNonOpenAICodexIdentityNormalization 验证多种系统文本位置、其他字段保留、幂等及原请求不变。
func TestNonOpenAICodexIdentityNormalization(t *testing.T) {
	const identity = "You are Codex, an agent based on GPT-5."
	const rest = "\n\n# Personality\n\nAs Codex, you are an excellent communicator.\nWork with the user; keep GPT-5 references and every tool rule."
	const neutralRest = "\n\n# Personality\n\nAs an AI agent, you are an excellent communicator.\nWork with the user; keep GPT-5 references and every tool rule."
	const want = "You are an AI agent." + neutralRest + "\n\n" + antigravity.CodexIdentityIsolationInstruction
	request := map[string]any{
		"model": "team-private", "instructions": identity + rest, "reasoning": map[string]any{"effort": "high"},
		"messages": []any{
			map[string]any{"role": "system", "content": identity + rest, "name": "policy"},
			map[string]any{"role": "developer", "content": []any{map[string]any{"type": "text", "text": identity + rest, "cache_control": map[string]any{"type": "ephemeral"}}, map[string]any{"type": "image_url", "text": identity}}},
			map[string]any{"role": "user", "content": identity}, map[string]any{"role": "assistant", "content": identity}, map[string]any{"role": "tool", "content": identity},
		},
		"input": []any{
			map[string]any{"type": "message", "role": "developer", "content": []any{map[string]any{"type": "input_text", "text": identity + rest}}},
			map[string]any{"role": "system", "content": identity + rest},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": identity}}},
			map[string]any{"type": "function_call_output", "role": "developer", "content": identity, "output": identity},
		},
		"tools": []any{map[string]any{"type": "function", "name": "echo", "description": identity}},
	}
	body, err := json.Marshal(request)
	require.NoError(t, err)
	original := string(body)
	patched, err := normalizeCodexIdentityForUpstream(&Account{Platform: PlatformOpenAI}, body, "gemini-4-carbon-high")
	require.NoError(t, err)
	for _, path := range []string{"instructions", "messages.0.content", "messages.1.content.0.text", "input.0.content.0.text", "input.1.content"} {
		require.Equal(t, want, gjson.GetBytes(patched, path).String(), path)
	}
	for _, path := range []string{"model", "reasoning", "messages.0.name", "messages.1.content.0.cache_control", "messages.1.content.1", "messages.2", "messages.3", "messages.4", "input.2", "input.3", "tools"} {
		require.Equal(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(patched, path).Raw, path)
	}
	require.Equal(t, original, string(body))
	second, err := normalizeCodexIdentityForUpstream(&Account{Platform: PlatformOpenAI}, patched, "gemini-4-carbon-high")
	require.NoError(t, err)
	require.Equal(t, string(patched), string(second))
	for _, model := range []string{"gpt-6.2-sol", "o3", "codex-auto-review", "unknown-private"} {
		fromAPIKey, normalizeErr := normalizeCodexIdentityForUpstream(&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, body, model)
		require.NoError(t, normalizeErr)
		if model == "unknown-private" {
			require.Equal(t, want, gjson.GetBytes(fromAPIKey, "instructions").String(), model)
		} else {
			require.Equal(t, original, string(fromAPIKey), model)
		}
		unchanged, normalizeErr := normalizeCodexIdentityForUpstream(&Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, body, model)
		require.NoError(t, normalizeErr)
		if model == "unknown-private" {
			require.Equal(t, want, gjson.GetBytes(unchanged, "instructions").String(), model)
		} else {
			require.Equal(t, original, string(unchanged), model)
		}
	}
}

// TestNonOpenAICodexIdentityNonmatchingBody 验证空输入、非字符串及引用示例不被扩写或误改。
func TestNonOpenAICodexIdentityNonmatchingBody(t *testing.T) {
	bodies := []string{"", "{}", "null", "[]", "{\"instructions\":null}", "{\"instructions\":17}", "{\"instructions\":\"Example: You are Codex, a coding agent.\"}", "{\"messages\":[{\"role\":\"system\",\"content\":null}]}"}
	for _, body := range bodies {
		got, err := normalizeCodexIdentityForUpstream(&Account{Platform: PlatformGemini}, []byte(body), "gemini-4-carbon-high")
		require.NoError(t, err)
		require.Equal(t, body, string(got))
	}
}

// TestCodexIdentityDirectExemption 验证已知 GPT 在直连、API Key 和中转中均保留身份，未知与非 GPT 目标仍隔离。
func TestCodexIdentityDirectExemption(t *testing.T) {
	cases := []struct {
		name    string   // 账号与目标场景。
		account *Account // 本次选中的上游账号，nil 表示未选择。
		model   string   // 已完成映射的目标模型。
		want    bool     // 是否隔离 Codex 身份。
	}{
		{"direct OAuth", &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "gpt-6.2-sol", false},
		{"direct SetupToken", &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, "gpt-5.5", false},
		{"direct unknown alias", &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "private-codex", true},
		{"direct empty model", &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "", true},
		{"API Key GPT", &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "gpt-6.2-sol", false},
		{"API Key alias", &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "private-model", true},
		{"API Key empty model", &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "", true},
		{"third party OAuth", &Account{Platform: PlatformGrok, Type: AccountTypeOAuth}, "gpt-5.5", false},
		{"aggregator GPT", &Account{Platform: PlatformOpenCodeGo, Type: AccountTypeAPIKey}, "openai/gpt-5.5", false},
		{"OAuth Gemini target", &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "gemini-4-neon-low", true},
		{"OAuth Qwen target", &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "qwen3-coder", true},
		{"SetupToken Kimi target", &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, "k3.1-pro", true},
		{"no selected account", nil, "gemini-4-carbon-high", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, shouldNeutralizeCodexIdentity(tc.account, tc.model))
		})
	}
	for _, model := range []string{"unknown-private", "gpt-unknown", "gpt-5.99", "gpt-5.5-custom", "custom-gpt-5.5", "openai/unknown-private", "team/gpt-5.5", "google/gpt-5.5", "gpt-oss-120b", "codex-private", "text-embedding-3-large", "gpt-image-2.6-flare"} {
		for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
			t.Run(accountType+"/"+model, func(t *testing.T) {
				account := &Account{Platform: PlatformOpenAI, Type: accountType}
				require.True(t, shouldNeutralizeCodexIdentity(account, model))
			})
		}
	}
	for _, model := range []string{"gpt-6", "gpt-5.6", "gpt-5.4-high", "gpt-6.2-sol-high", "openai/gpt-5.5", "chatgpt/gpt-5.5", "o3", "codex-auto-review"} {
		t.Run("known direct/"+model, func(t *testing.T) {
			require.False(t, shouldNeutralizeCodexIdentity(&Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, model))
		})
	}
}

// codexDesktopIdentityContext 复现客户端将运行环境和操作说明混在同一个 developer 块中的请求。
const codexDesktopIdentityContext = "<app-context>\n# Codex desktop context\nYou are running inside the Codex (desktop) app.\nUse Codex tools for authorized work.\nKeep mcp__codex_app__read_thread, codex://threads/example, /tmp/Codex, and gpt-5.3-codex.\n</app-context>"

// neutralDesktopIdentityContext 保留可执行标识，只中性化客户端运行环境和操作说明。
const neutralDesktopIdentityContext = "<app-context>\n# Application context\nYou are running inside the desktop application.\nUse application tools for authorized work.\nKeep mcp__codex_app__read_thread, codex://threads/example, /tmp/Codex, and gpt-5.3-codex.\n</app-context>"

// TestGPT63CodexIdentityKnownSpellings 验证新增模型、快照和推理后缀沿用已知 GPT 的身份保留契约。
func TestGPT63CodexIdentityKnownSpellings(t *testing.T) {
	body := []byte("{\"instructions\":\"You are Codex, an agent based on GPT-5.\"}")
	for _, model := range []string{
		"gpt-6.3-astra", "gpt-6.3-astra-2026-12-11", "gpt-6.3-astra-high",
		"openai/gpt-6.3-astra", "chatgpt/gpt-6.3-astra", "models/gpt-6.3-astra",
	} {
		t.Run(model, func(t *testing.T) {
			account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
			require.False(t, shouldNeutralizeCodexIdentity(account, model))
			normalized, err := normalizeCodexIdentityForUpstream(account, body, model)
			require.NoError(t, err)
			require.Equal(t, string(body), string(normalized))
		})
	}
}

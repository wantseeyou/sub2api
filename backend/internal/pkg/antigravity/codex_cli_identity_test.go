package antigravity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNeutralizeCodexCLIFallback 验证内置回退身份句被中和，后续指令及引用保持原样。
func TestNeutralizeCodexCLIFallback(t *testing.T) {
	for _, identity := range []string{
		"You are a coding agent running in the Codex CLI.",
		"You are a coding agent running in the Codex CLI, a terminal-based coding assistant.",
	} {
		t.Run(identity, func(t *testing.T) {
			const rest = "\n\n# Rules\n  Keep GPT-5 references and all tool instructions.\n"
			require.Equal(t, "You are an AI agent."+rest+"\n\n"+CodexIdentityIsolationInstruction, NeutralizeSystemIdentity(identity+rest))
			require.Equal(t, "Example:\n"+identity, NeutralizeSystemIdentity("Example:\n"+identity))
			require.Equal(t, identity+"example", NeutralizeSystemIdentity(identity+"example"))
		})
	}
}

// TestCodexIdentityIsolationFullPrompt 复现正文自称残留，并约束客户端、配置与实际模型的身份隔离。
func TestCodexIdentityIsolationFullPrompt(t *testing.T) {
	const opener = "You are Codex, an agent based on GPT-5."
	const personality = "\n\n# Personality\n\nAs Codex, you are an excellent communicator."
	const context = "\n\n# Codex desktop context\nYou are running inside the Codex (desktop) app.\nUse tools for requested work; keep /tmp/Codex and gpt-6-astra configuration examples."
	const examples = "\n\nExamples:\n> As Codex, you are an excellent communicator.\n\"As Codex, you are an excellent communicator.\"\n\x60\x60\x60text\nAs Codex, you are an excellent communicator.\n\x60\x60\x60\n~~~text\nAs Codex, you are an excellent communicator.\n~~~\n    As Codex, you are an excellent communicator."
	got := NeutralizeCodexSystemIdentity(opener + personality + context + examples)
	require.Contains(t, got, "You are an AI agent.\n\n# Personality\n\nAs an AI agent, you are an excellent communicator.")
	require.NotContains(t, got, "# Codex desktop context")
	require.NotContains(t, got, "inside the Codex")
	require.Contains(t, got, "# Application context\nYou are running inside the desktop application.")
	require.Contains(t, got, "Use tools for requested work; keep /tmp/Codex and gpt-6-astra configuration examples."+examples, "路径、配置示例和引用必须完整保留")
	require.Contains(t, got, "# Model identity")
	require.NotContains(t, CodexIdentityIsolationInstruction, "Codex", "隔离规则自身不得泄露客户端品牌")
	require.Contains(t, got, "Introduce yourself as an AI assistant")
	require.Contains(t, got, "local/default model settings")
	require.Contains(t, got, "Do not call tools or inspect configuration merely to infer your identity.")
	require.Contains(t, got, "explicitly asks to inspect configuration")
	require.Equal(t, got, NeutralizeCodexSystemIdentity(got), "多层转发不得重复追加隔离规则")
}

// TestCodexIdentityIsolationContext 验证独立人格块和桌面环境块也生效，普通指令、引用和示例保持原样。
func TestCodexIdentityIsolationContext(t *testing.T) {
	for _, text := range []string{
		"As Codex, you are an excellent communicator.",
		"# Personality\n\nAs Codex, you are an excellent communicator.",
		"# Codex desktop context\nYou are running inside the Codex (desktop) app.",
	} {
		t.Run(text, func(t *testing.T) {
			got := NeutralizeCodexSystemIdentity(text)
			require.Contains(t, got, "# Model identity")
			if !strings.HasPrefix(text, "# Codex desktop context") {
				require.Contains(t, got, "As an AI agent, you are an excellent communicator.")
			}
			require.Equal(t, got, NeutralizeCodexSystemIdentity(got))
		})
	}
	for _, text := range []string{
		"", "You are an AI agent.", "You are a helpful assistant. Use Codex CLI when requested.",
		"Example:\nYou are Codex, a coding agent.", "Example:\nAs Codex, you are an excellent communicator.",
		"\x60\x60\x60text\n# Personality\nAs Codex, you are an excellent communicator.\n\x60\x60\x60",
		"> # Codex desktop context\n> You are running inside the Codex (desktop) app.",
	} {
		require.Equal(t, text, NeutralizeCodexSystemIdentity(text))
	}
}

// TestCodexIdentityIsolationBodyModelClaims 验证正文中的直接模型自称也被中和，模型示例和厂商引用保留。
func TestCodexIdentityIsolationBodyModelClaims(t *testing.T) {
	const text = "You are Codex, a coding agent.\n\n# Personality\n\nAs Codex, you are an agent based on GPT-5. Keep this workflow.\n\nYou are Codex, an agent based on GPT-6.\n\nYou are an agent based on GPT-5.\n\nExample identity:\nYou are Codex, an agent based on GPT-5.\n\nPrefer GPT-5 examples and keep all workspace rules."
	const want = "You are an AI agent.\n\n# Personality\n\nYou are an AI agent. Keep this workflow.\n\nYou are an AI agent.\n\nYou are an AI agent.\n\nExample identity:\nYou are Codex, an agent based on GPT-5.\n\nPrefer GPT-5 examples and keep all workspace rules."
	require.Equal(t, want+"\n\n"+CodexIdentityIsolationInstruction, NeutralizeCodexSystemIdentity(text))
	require.Equal(t, "You are an agent based on GPT-5.", NeutralizeCodexSystemIdentity("You are an agent based on GPT-5."))
}

// TestCodexIdentityIsolationQuotedBlocks 验证已识别 Codex 上下文中的代码围栏、缩进代码及引用不会被当作直接自称。
func TestCodexIdentityIsolationQuotedBlocks(t *testing.T) {
	const identity = "You are Codex, a coding agent."
	const selfClaim = "As Codex, you are an excellent communicator."
	for _, example := range []string{
		"\x60\x60\x60text\n" + selfClaim + "\n" + identity + "\n\x60\x60\x60",
		"~~~text\n" + selfClaim + "\n" + identity + "\n~~~",
		"\x60\x60\x60\x60text\n\x60\x60\x60\n" + selfClaim + "\n\x60\x60\x60\x60",
		"    " + selfClaim + "\n\t" + identity,
		"> " + selfClaim + "\n\"" + identity + "\"",
	} {
		t.Run(example, func(t *testing.T) {
			text := identity + "\n\n" + example + "\n\n" + selfClaim
			want := "You are an AI agent.\n\n" + example + "\n\nAs an AI agent, you are an excellent communicator.\n\n" + CodexIdentityIsolationInstruction
			require.Equal(t, want, NeutralizeCodexSystemIdentity(text))
		})
	}
}

// TestCodexIdentityIsolationDesktopContext 验证桌面能力说明去品牌化，而实际工具、模型、路径和引用仍可使用。
func TestCodexIdentityIsolationDesktopContext(t *testing.T) {
	const context = "<app-context>\n# Codex desktop context\nYou are running inside the Codex (desktop) app, which allows some additional features not available in the CLI alone:\n\n### Thread Coordination\n- Manage Codex itself through the tools.\n- Codex threads and Codex tasks are application conversations.\n- Open files in Codex panels.\n- Use the Codex app when requested.\n- Codex: keep useful actions.\n"
	const technical = "- Keep /tmp/Codex, C:\\Codex\\work, ~/.codex/config.toml, codex://threads/example, https://example.com/Codex, mcp__codex_app__read_thread and gpt-5.3-codex.\n- Call \x60mcp__codex_app__read_thread\x60; preserve \x60Codex app\x60 as a code example.\n> You are running inside the Codex (desktop) app.\n\nExample:\nYou are running inside the Codex (desktop) app.\n\n"
	const unrelated = "</app-context>\nDiscuss Codex source code when asked."
	got := NeutralizeCodexSystemIdentity(context + technical + unrelated)
	require.Contains(t, got, "# Application context\nYou are running inside the desktop application, which allows some additional features not available in the CLI alone:")
	require.Contains(t, got, "- Manage application itself through the tools.")
	require.Contains(t, got, "- application threads and application tasks are application conversations.")
	require.Contains(t, got, "- Open files in application panels.")
	require.Contains(t, got, "- Use the application when requested.")
	require.Contains(t, got, "- application: keep useful actions.")
	require.Contains(t, got, technical+unrelated, "技术标识和应用上下文外的正常品牌讨论必须保留")
	require.NotContains(t, got, context)
	require.NotContains(t, CodexIdentityIsolationInstruction, "Codex")
	require.Equal(t, got, NeutralizeCodexSystemIdentity(got))
}

// TestCodexIdentityIsolationRuntimeDeclaration 验证无标题或分离的运行环境声明也不会传给非直连模型。
func TestCodexIdentityIsolationRuntimeDeclaration(t *testing.T) {
	for _, declaration := range []string{
		"You are running inside the Codex (desktop) app.",
		"You are running inside the Codex app.",
		"You are running in the Codex CLI.",
	} {
		for _, prefix := range []string{"", "Keep all workspace rules.\n\n"} {
			got := NeutralizeCodexSystemIdentity(prefix + declaration)
			require.NotContains(t, got, "Codex")
			require.Contains(t, got, prefix)
			require.Contains(t, got, CodexIdentityIsolationInstruction)
			require.Equal(t, got, NeutralizeCodexSystemIdentity(got))
		}
	}
}

// TestCodexIdentityIsolationLeadingIndentedCode 验证系统块开头的缩进代码不是助手自身的身份声明。
func TestCodexIdentityIsolationLeadingIndentedCode(t *testing.T) {
	for _, identity := range []string{"You are Codex, a coding agent.", "You are Codex, an agent based on GPT-5.", "You are GPT-5 running in the Codex CLI.", "You are a coding agent running in the Codex CLI."} {
		for _, prefix := range []string{"    ", "\t", "\n    ", " \t\r\n    "} {
			text := prefix + identity + "\n    Keep example indentation."
			require.Equal(t, text, NeutralizeCodexSystemIdentity(text))
			require.Equal(t, text, NeutralizeSystemIdentity(text))
		}
	}
}

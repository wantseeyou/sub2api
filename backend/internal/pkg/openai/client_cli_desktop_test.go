package openai

import "testing"

// TestIsCodexCLIOrDesktopRequest 验证 CLI/桌面版准入及扩展、SDK、第三方身份的拒绝边界。
func TestIsCodexCLIOrDesktopRequest(t *testing.T) {
	tests := []struct {
		name       string // 验证场景
		ua         string // 原始 User-Agent
		originator string // 原始客户端来源
		want       bool   // 预期是否允许
	}{
		{"CLI", "codex_cli_rs/0.146.1 (Linux; x86_64)", "codex_cli_rs", true},
		{"TUI", "codex-tui/0.146.1 (Mac OS; arm64) ghostty/1 (codex-tui; 0.146.1)", "codex-tui", true},
		{"exec", "codex_exec/0.146.1 (Linux; x86_64) xterm (codex_exec; 0.146.1)", "codex_exec", true},
		{"桌面版", "Codex Desktop/0.146.1 (Mac OS; arm64) unknown (Codex Desktop; 26.616.71553)", "Codex Desktop", true},
		{"桌面旧名称", "codex_app/0.146.1 (Mac OS; arm64)", "codex_app", true},
		{"桌面历史名称", "codex_chatgpt_desktop/0.146.1", "codex_chatgpt_desktop", true},
		{"CLI无需originator", "codex_cli_rs/0.146.1", "", true},
		{"忽略大小写和边界空白", " CODEX_CLI_RS/0.146.1 ", " codex_cli_rs ", true},
		{"CLI覆盖来源", "cccc/0.146.1 (Mac OS; arm64) terminal (codex-tui; 0.146.1)", "cccc", true},
		{"VSCode", "codex_vscode/0.146.1", "codex_vscode", false},
		{"Copilot扩展", "codex_vscode_copilot/0.146.1", "codex_vscode_copilot", false},
		{"SDK", "codex_sdk_ts/0.146.1", "codex_sdk_ts", false},
		{"Atlas", "codex_atlas/0.146.1", "codex_atlas", false},
		{"非桌面Codex名称", "Codex Custom/0.146.1", "Codex Custom", false},
		{"第三方app-server", "Claude Code/0.146.1 (Linux; x86_64)", "Claude Code", false},
		{"普通API客户端", "OpenAI/Python 1.0", "", false},
		{"curl", "curl/8.0.1", "", false},
		{"空身份", "", "", false},
		{"只有官方originator", "curl/8.0.1", "codex_cli_rs", false},
		{"CLI前缀但SDK来源", "codex_cli_rs/0.146.1", "codex_sdk_ts", false},
		{"CLI前缀但第三方来源", "codex_cli_rs/0.146.1", "opencode", false},
		{"CLI前缀但第三方尾部", "codex_cli_rs/0.146.1 (Linux; x86_64) terminal (Claude Code; 0.146.1)", "codex_cli_rs", false},
		{"桌面前缀但第三方尾部", "Codex Desktop/0.146.1 (Linux; x86_64) terminal (Claude Code; 0.146.1)", "Codex Desktop", false},
		{"第三方开发版尾部", "codex_cli_rs/0.146.1 (Windows 11; arm64) terminal (Claude Code; dev)", "codex_cli_rs", false},
		{"第三方带v版本尾部", "Codex Desktop/0.146.1 (Mac OS; arm64) terminal (Claude Code; v1.2.3)", "Codex Desktop", false},
		{"第三方简写版本尾部", "codex_cli_rs/0.146.1 (Linux; x86_64) terminal (Claude Code; 1.0)", "codex_cli_rs", false},
		{"未知系统且架构像版本号", "codex_cli_rs/0.146.1 (Future OS; 1.0.0)", "codex_cli_rs", true},
		{"扩展前缀不能借CLI尾部放行", "codex_vscode/0.146.1 (Linux; x86_64) terminal (codex-tui; 0.146.1)", "codex_vscode", false},
		{"中段CLI标记", "Mozilla/5.0 codex_cli_rs/0.146.1", "", false},
		{"版本缺失", "codex_cli_rs/dev", "codex_cli_rs", false},
		{"拒绝控制字符", "codex_cli_rs/0.146.1\r\n", "codex_cli_rs", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsCodexCLIOrDesktopRequest(tt.ua, tt.originator); got != tt.want {
				t.Fatalf("IsCodexCLIOrDesktopRequest() = %v, want %v", got, tt.want)
			}
		})
	}
}

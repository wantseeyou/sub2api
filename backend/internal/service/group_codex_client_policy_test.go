package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

// TestNormalizeGroupCodexClientPolicy 验证两种版本独立归一化、拒绝非法值且空值关闭下限。
func TestNormalizeGroupCodexClientPolicy(t *testing.T) {
	valid, err := normalizeGroupCodexClientPolicy(GroupCodexClientPolicy{MinCLIVersion: " 0.178.0 ", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true})
	require.NoError(t, err)
	require.Equal(t, "0.178.0", valid.MinCLIVersion)
	require.True(t, valid.AllowAppServerClients)
	_, err = normalizeGroupCodexClientPolicy(GroupCodexClientPolicy{})
	require.NoError(t, err)
	for _, invalid := range []string{"0.178", "v0.178.0", "abc", "0.178.0junk", "-1.0.0"} {
		_, err = normalizeGroupCodexClientPolicy(GroupCodexClientPolicy{MinCLIVersion: invalid})
		require.Equal(t, "INVALID_CODEX_CLI_MIN_VERSION", infraerrors.Reason(err))
		_, err = normalizeGroupCodexClientPolicy(GroupCodexClientPolicy{MinDesktopVersion: invalid})
		require.Equal(t, "INVALID_CODEX_DESKTOP_MIN_VERSION", infraerrors.Reason(err))
	}
}

// TestVerifiedGroupCodexPolicySupersedesLegacyAccountRules 验证只有可信分组准入可以接管旧账号规则，直接调用仍保持原契约。
func TestVerifiedGroupCodexPolicySupersedesLegacyAccountRules(t *testing.T) {
	context := hdrCtx(map[string]string{"User-Agent": "Claude Code/0.180.0", "originator": "Claude Code"})
	account := codexOnlyAccount()
	service := &OpenAIGatewayService{}
	legacy := service.detectCodexClientRestriction(context, account, nil)
	require.True(t, legacy.Enabled)
	require.False(t, legacy.Matched)
	context.Request = context.Request.WithContext(WithVerifiedGroupCodexAdmission(context.Request.Context()))
	group := service.detectCodexClientRestriction(context, account, nil)
	require.False(t, group.Enabled)
	require.Equal(t, "group_codex_client_policy_enforced", group.Reason)
}

// TestGroupCodexPolicyAcrossOperatingSystems 验证三个系统及未知 OS 使用相同客户端规则，而不是按 OS 文本误拒。
func TestGroupCodexPolicyAcrossOperatingSystems(t *testing.T) {
	policy := GroupCodexClientPolicy{MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1"}
	for _, os := range []string{"Mac OS 26.0; arm64", "Windows 11; x86_64", "Linux 6.12; x86_64", "Ubuntu 24.04; aarch64", "unknown"} {
		t.Run(os, func(t *testing.T) {
			cli := http.Header{}
			cli.Set("User-Agent", fmt.Sprintf("codex-tui/0.180.0 (%s) terminal (codex-tui; 0.180.0)", os))
			identity, violation := ValidateGroupCodexClientHeaders(cli, policy, CodexRestrictionPolicy{})
			require.Nil(t, violation)
			require.Equal(t, openai.CodexClientCLI, identity.Kind)
			desktop := http.Header{}
			desktop.Set("User-Agent", fmt.Sprintf("Codex Desktop/0.180.0 (%s) terminal (Codex Desktop; 26.1223.1)", os))
			identity, violation = ValidateGroupCodexClientHeaders(desktop, policy, CodexRestrictionPolicy{})
			require.Nil(t, violation)
			require.Equal(t, openai.CodexClientDesktop, identity.Kind)
			require.Equal(t, "26.1223.1", identity.DesktopVersion)
		})
	}
}

// TestGroupCodexPolicyVersionSources 验证 CLI 内核与桌面 App 版本不混用，兼容 TUI 连接桌面共享服务。
func TestGroupCodexPolicyVersionSources(t *testing.T) {
	policy := GroupCodexClientPolicy{MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1"}
	tests := []struct {
		name    string // 场景名称。
		ua      string // 原始 UA。
		version string // 桌面 version 头。
		code    string // 空表示允许，否则为预期拒绝原因。
	}{
		{"CLI边界", "codex_cli_rs/0.178.0", "", ""},
		{"CLI过低", "codex_cli_rs/0.177.9", "26.1223.1", "client_version_too_low"},
		{"CLI预发布低于正式版", "codex_cli_rs/0.178.0-rc.1", "", "client_version_too_low"},
		{"桌面从header取App版", "Codex Desktop/0.170.0 (Windows 11; x86_64)", "26.1223.1", ""},
		{"桌面从后缀取App版", "Codex Desktop/0.170.0 (Linux; x86_64) unknown (Codex Desktop; 26.1223.1)", "", ""},
		{"桌面App过低不看内核新旧", "Codex Desktop/0.999.0 (Mac OS; arm64) unknown (Codex Desktop; 26.1222.9)", "", "client_version_too_low"},
		{"桌面缺少App版本不借内核填充", "Codex Desktop/26.1223.1 (Mac OS; arm64)", "", "client_version_missing"},
		{"非法显式header不借后缀兜底", "Codex Desktop/0.180.0 (Mac OS; arm64) unknown (Codex Desktop; 26.1223.1)", "invalid", "client_version_missing"},
		{"共享桌面服务TUI使用内核门槛", "Codex Desktop/0.180.0 (Mac OS; arm64) terminal (codex-tui; 0.180.0)", "0.180.0", ""},
		{"无OS说明也允许CLI", "codex-cli/0.180.0", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{}
			header.Set("User-Agent", tt.ua)
			header.Set("version", tt.version)
			_, violation := ValidateGroupCodexClientHeaders(header, policy, CodexRestrictionPolicy{})
			if tt.code == "" {
				require.Nil(t, violation)
			} else {
				require.NotNil(t, violation)
				require.Equal(t, tt.code, violation.Code)
			}
		})
	}
}

// TestGroupCodexPolicyAppServerAndBlacklist 验证 app-server 默认拒绝、显式放行仍受内核门槛与全局黑名单约束。
func TestGroupCodexPolicyAppServerAndBlacklist(t *testing.T) {
	header := http.Header{}
	header.Set("User-Agent", "Claude Code/0.180.0 (Linux; x86_64) terminal (Claude Code; 2.0.0)")
	header.Set("originator", "Claude Code")
	global := CodexRestrictionPolicy{AllowAppServerClients: true, Whitelist: []openai.AllowedClientEntry{{Originator: "Claude Code", UAContains: []string{"Claude Code/"}}}}
	_, violation := ValidateGroupCodexClientHeaders(header, GroupCodexClientPolicy{}, global)
	require.Equal(t, "app_server_not_allowed", violation.Code)
	policy := GroupCodexClientPolicy{AllowAppServerClients: true, MinCLIVersion: "0.178.0"}
	identity, violation := ValidateGroupCodexClientHeaders(header, policy, global)
	require.Nil(t, violation)
	require.Equal(t, openai.CodexClientAppServer, identity.Kind)
	policy.MinCLIVersion = "0.181.0"
	_, violation = ValidateGroupCodexClientHeaders(header, policy, global)
	require.Equal(t, "client_version_too_low", violation.Code)
	global.Blacklist = []openai.AllowedClientEntry{{Originator: "Claude Code"}}
	_, violation = ValidateGroupCodexClientHeaders(header, policy, global)
	require.Equal(t, "client_blacklisted", violation.Code)
	signals := GroupCodexFingerprintSignals(CodexRestrictionPolicy{}, openai.CodexClientAppServer)
	require.False(t, GroupCodexHeaderFingerprintAllowed(header, signals), "app-server 放行不能退化为只有名称")
	header.Set("x-codex-window-id", "test")
	require.True(t, GroupCodexHeaderFingerprintAllowed(header, signals))
}

// TestGroupCodexBodyFingerprint 验证 HTTP 正文与 WS 首帧、后续帧都要满足已冻结的正文要求。
func TestGroupCodexBodyFingerprint(t *testing.T) {
	signals := []openai.EngineFingerprintSignal{{Type: openai.FingerprintSignalBodyPath, Match: []string{"client_metadata.x-codex-window-id"}, Required: true}}
	ctx := WithGroupCodexBodyFingerprint(context.Background(), signals)
	require.True(t, GroupCodexHeaderFingerprintAllowed(nil, signals), "握手尚无正文，不能提前误拒")
	require.False(t, GroupCodexBodyFingerprintAllowed(ctx, nil))
	require.True(t, GroupCodexBodyFingerprintAllowed(ctx, []byte(`{"client_metadata":{"x-codex-window-id":"test"}}`)))
	require.False(t, GroupCodexBodyFingerprintAllowed(ctx, []byte(`{"model":"gpt-5.4"}`)))
	require.True(t, GroupCodexBodyFingerprintAllowed(context.Background(), nil), "未开启分组规则不增加正文要求")
}

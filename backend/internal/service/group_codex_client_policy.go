package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"golang.org/x/mod/semver"
)

// CodexGroupClientViolation 描述可直接反馈给客户端的分组准入失败，不包含原始请求或凭据。
type CodexGroupClientViolation struct {
	Code    string // 稳定的拒绝原因，供 HTTP/WS 与运维分类使用。
	Message string // 客户端可读的失败原因；版本失败包含正确的客户端类型与版本下限。
}

// normalizeGroupCodexClientPolicy 校验独立版本门槛，避免将错误配置落库或静默忽略。
func normalizeGroupCodexClientPolicy(policy GroupCodexClientPolicy) (GroupCodexClientPolicy, error) {
	if policy.Mode != "" && policy.Mode != "inherit" && policy.Mode != "override" {
		return policy, infraerrors.BadRequest("INVALID_CODEX_CLIENT_POLICY_MODE", "mode must be inherit or override")
	}
	policy.MinCLIVersion = strings.TrimSpace(policy.MinCLIVersion)
	policy.MinDesktopVersion = strings.TrimSpace(policy.MinDesktopVersion)
	if policy.MinCLIVersion != "" && !openai.IsValidCodexClientVersion(policy.MinCLIVersion) {
		return policy, infraerrors.BadRequest("INVALID_CODEX_CLI_MIN_VERSION", "min_cli_version must be a valid SemVer, such as 0.178.0")
	}
	if policy.MinDesktopVersion != "" && !openai.IsValidCodexClientVersion(policy.MinDesktopVersion) {
		return policy, infraerrors.BadRequest("INVALID_CODEX_DESKTOP_MIN_VERSION", "min_desktop_version must be a valid Desktop App SemVer, such as 26.1223.1")
	}
	return policy, nil
}

// GroupCodexClientPolicyInherits 让新组和空旧策略继承默认，同时保留旧非默认策略的独立语义。
func GroupCodexClientPolicyInherits(policy GroupCodexClientPolicy) bool {
	if policy.Mode != "" {
		return policy.Mode == "inherit"
	}
	return policy.MinCLIVersion == "" && policy.MinDesktopVersion == "" && !policy.AllowAppServerClients
}

// ResolveGroupCodexClientPolicy 在入口合并当前默认值，不把有效策略固化进分组或 API Key 缓存。
func ResolveGroupCodexClientPolicy(policy GroupCodexClientPolicy, defaults CodexClientDefaults) GroupCodexClientPolicy {
	if !GroupCodexClientPolicyInherits(policy) {
		return policy
	}
	return GroupCodexClientPolicy{Mode: "inherit", MinCLIVersion: defaults.MinCLIVersion,
		MinDesktopVersion: defaults.MinDesktopVersion, AllowAppServerClients: defaults.AllowAppServerClients}
}

// ValidateGroupCodexClientHeaders 对所有上游凭证统一校验客户端类型、黑名单与各自版本，OS 不参与决策。
func ValidateGroupCodexClientHeaders(header http.Header, policy GroupCodexClientPolicy, global CodexRestrictionPolicy) (openai.CodexClientIdentity, *CodexGroupClientViolation) {
	ua, originator := header.Get("User-Agent"), header.Get("originator")
	if openai.MatchDenyEntries(ua, originator, global.Blacklist) {
		return openai.CodexClientIdentity{}, &CodexGroupClientViolation{Code: "client_blacklisted", Message: "This client is not allowed in this group"}
	}
	identity := openai.IdentifyCodexClient(ua, originator, header.Get("version"))
	minimum := policy.MinCLIVersion
	version := identity.CoreVersion
	switch identity.Kind {
	case openai.CodexClientCLI:
	case openai.CodexClientDesktop:
		minimum, version = policy.MinDesktopVersion, identity.DesktopVersion
	case openai.CodexClientAppServer:
		if !policy.AllowAppServerClients {
			return identity, &CodexGroupClientViolation{Code: "app_server_not_allowed", Message: "This group only allows Codex CLI and Codex Desktop"}
		}
	default:
		return identity, &CodexGroupClientViolation{Code: "client_not_allowed", Message: "This group only allows Codex CLI and Codex Desktop"}
	}
	if minimum == "" {
		return identity, nil
	}
	label := "Codex CLI/Core"
	if identity.Kind == openai.CodexClientDesktop {
		label = "Codex Desktop App"
	}
	if version == "" {
		return identity, &CodexGroupClientViolation{Code: "client_version_missing", Message: fmt.Sprintf("Cannot determine %s version; this group requires %s or newer. Update the client or check its version header.", label, minimum)}
	}
	if semver.Compare("v"+version, "v"+minimum) < 0 {
		return identity, &CodexGroupClientViolation{Code: "client_version_too_low", Message: fmt.Sprintf("Your %s version (%s) is below this group's minimum (%s). Please update %s.", label, version, minimum, label)}
	}
	return identity, nil
}

// GroupCodexFingerprintSignals 复用全局指纹配置；额外放行 app-server 时不能因取消全部勾选而退化为仅凭名称放行。
func GroupCodexFingerprintSignals(global CodexRestrictionPolicy, kind openai.CodexClientKind) []openai.EngineFingerprintSignal {
	if kind == openai.CodexClientAppServer {
		for _, signal := range global.EngineFingerprintSignals {
			if signal.Required {
				return global.EngineFingerprintSignals
			}
		}
		return openai.DefaultEngineFingerprintSignals
	}
	return global.EngineFingerprintSignals
}

// GroupCodexHeaderFingerprintAllowed 在握手/HTTP 入口校验头部信号，正文信号留到正文可用时检查。
func GroupCodexHeaderFingerprintAllowed(header http.Header, signals []openai.EngineFingerprintSignal) bool {
	for _, signal := range signals {
		if signal.Type != openai.FingerprintSignalBodyPath && !openai.EvaluateEngineFingerprint(header, nil, []openai.EngineFingerprintSignal{signal}) {
			return false
		}
	}
	return true
}

// groupCodexBodyFingerprintKey 隔离 WS 延迟校验状态，只能由可信的分组准入中间件建立。
type groupCodexBodyFingerprintKey struct{}

// groupCodexAdmissionKey 隔离已完成分组准入的请求，防止旧账号规则再次覆盖分组的显式权限。
type groupCodexAdmissionKey struct{}

// WithVerifiedGroupCodexAdmission 标记已通过分组准入的可信请求，不允许通过客户端报文建立此状态。
func WithVerifiedGroupCodexAdmission(ctx context.Context) context.Context {
	return context.WithValue(ctx, groupCodexAdmissionKey{}, true)
}

// HasVerifiedGroupCodexAdmission 仅让已通过分组入口的请求跳过旧账号级规则，保留原有直接调用契约。
func HasVerifiedGroupCodexAdmission(ctx context.Context) bool {
	verified, _ := ctx.Value(groupCodexAdmissionKey{}).(bool)
	return verified
}

// WithGroupCodexBodyFingerprint 为 WS 保存正文指纹要求；不读取不存在的握手正文，也不提前放行首帧。
func WithGroupCodexBodyFingerprint(ctx context.Context, signals []openai.EngineFingerprintSignal) context.Context {
	for _, signal := range signals {
		if signal.Required && signal.Type == openai.FingerprintSignalBodyPath {
			return context.WithValue(ctx, groupCodexBodyFingerprintKey{}, signals)
		}
	}
	return ctx
}

// GroupCodexBodyFingerprintAllowed 在原始 HTTP 正文或每个 WS turn 上执行同一正文指纹要求。
func GroupCodexBodyFingerprintAllowed(ctx context.Context, body []byte) bool {
	signals, _ := ctx.Value(groupCodexBodyFingerprintKey{}).([]openai.EngineFingerprintSignal)
	for _, signal := range signals {
		if signal.Type == openai.FingerprintSignalBodyPath && !openai.EvaluateEngineFingerprint(nil, body, []openai.EngineFingerprintSignal{signal}) {
			return false
		}
	}
	return true
}

package openai

import (
	"strings"

	"golang.org/x/mod/semver"
)

// CodexClientKind 区分实际客户端类型，避免把所有使用 Codex 内核的程序都当作 CLI。
type CodexClientKind string

const (
	CodexClientCLI       CodexClientKind = "cli"        // 官方 CLI、交互式 TUI 和 exec。
	CodexClientDesktop   CodexClientKind = "desktop"    // Codex 桌面应用。
	CodexClientAppServer CodexClientKind = "app_server" // 扩展、SDK 或自报内嵌内核的第三方客户端，需额外授权及指纹校验。
)

// CodexClientIdentity 保留准入所需的客户端类型与各自版本，不用操作系统文本推断身份。
type CodexClientIdentity struct {
	Kind           CodexClientKind // 空值表示无法识别或身份声明冲突。
	CoreVersion    string          // UA 产品名之后的内核版本，适用于 CLI 与 app-server。
	DesktopVersion string          // version 头或明确桌面后缀中的 App 版本，不以 UA 首段内核版代替。
}

// IdentifyCodexClient 从有界的原始请求头识别客户端；系统/架构仅为环境描述，不参与准入。
func IdentifyCodexClient(userAgent, originator, version string) CodexClientIdentity {
	if len(userAgent) > 4096 || len(originator) > codexOriginatorMaxLen || len(version) > 128 ||
		!validCodexUserAgentValue(userAgent) || !validCodexUserAgentValue(originator) || !validCodexUserAgentValue(version) {
		return CodexClientIdentity{}
	}
	ua := strings.TrimSpace(userAgent)
	leading, rest, found := strings.Cut(ua, "/")
	leading = strings.TrimSpace(leading)
	if !found || !isSaneCodexOriginator(leading) {
		return CodexClientIdentity{}
	}
	end := strings.IndexAny(rest, " (")
	if end >= 0 {
		rest = rest[:end]
	}
	coreVersion := parseCodexClientVersion(rest)
	if coreVersion == "" {
		return CodexClientIdentity{}
	}
	trailerName, trailerVersion := codexClientVersionTrailer(ua)
	kind := codexClientNameKind(leading)
	origin := normalizeCodexClientHeader(originator)
	trailerKind := codexClientNameKind(trailerName)
	if trailerName != "" {
		if kind == CodexClientDesktop && trailerKind == CodexClientCLI {
			if strings.TrimSpace(version) == "" || strings.TrimSpace(version) == coreVersion {
				// TUI 连接桌面共享 app-server 时前缀仍是 Desktop，真实调用方由 TUI 后缀标识。
				kind = CodexClientCLI
			}
		} else if kind == "" && !isCodexCoreIntegrationName(leading) && (origin == "" || origin == normalizeCodexClientHeader(leading)) {
			// 官方 originator override 只改首段，明确的 CLI/桌面后缀仍可恢复类型。
			kind = trailerKind
		} else if trailerKind != kind {
			kind = ""
		}
	}
	if kind == CodexClientCLI || kind == CodexClientDesktop {
		if origin != "" && codexClientNameKind(origin) != kind && origin != normalizeCodexClientHeader(leading) {
			return CodexClientIdentity{}
		}
	} else {
		// 已知扩展/SDK 和自定义 app-server 不默认放行；自定义名称必须与 originator 成对。
		if !isCodexCoreIntegrationName(leading) && (origin == "" || origin != normalizeCodexClientHeader(leading)) {
			return CodexClientIdentity{}
		}
		kind = CodexClientAppServer
	}
	identity := CodexClientIdentity{Kind: kind, CoreVersion: coreVersion}
	if kind == CodexClientDesktop {
		appVersion := strings.TrimSpace(version)
		if appVersion == "" && trailerKind == CodexClientDesktop {
			appVersion = trailerVersion
		}
		// 显式 version 非法时不从其他位置兜底，避免把内核版本误当桌面应用版本。
		identity.DesktopVersion = parseCodexClientVersion(appVersion)
	}
	return identity
}

// IsCodexCLIOrDesktopRequest 识别 CLI/桌面版的原始客户端身份，不放行扩展、SDK 或任意 Codex 名称。
func IsCodexCLIOrDesktopRequest(userAgent, originator string) bool {
	identity := IdentifyCodexClient(userAgent, originator, "")
	return identity.Kind == CodexClientCLI || identity.Kind == CodexClientDesktop
}

// codexClientNameKind 仅把确定的 CLI/桌面产品名归入默认允许范围。
func codexClientNameKind(name string) CodexClientKind {
	switch normalizeCodexClientHeader(name) {
	case "codex_cli_rs", "codex-cli", "codex-tui", "codex_exec":
		return CodexClientCLI
	case "codex_app", "codex_chatgpt_desktop", "codex desktop":
		return CodexClientDesktop
	default:
		return ""
	}
}

// isCodexCoreIntegrationName 标识使用内核版本的已知集成产品，但不把它们视为官方 CLI。
func isCodexCoreIntegrationName(name string) bool {
	switch normalizeCodexClientHeader(name) {
	case "codex_vscode", "codex_vscode_copilot", "codex_sdk_ts", "codex_python_sdk", "codex-app-server", "codex-app-server-sdk", "codex_mcp_server", "codex_atlas":
		return true
	default:
		return false
	}
}

// codexClientVersionTrailer 识别末尾的客户端声明；非法版本不能抹掉明确的第三方身份。
func codexClientVersionTrailer(ua string) (string, string) {
	last := strings.LastIndexByte(ua, '(')
	if last < 0 || !strings.HasSuffix(ua, ")") {
		return "", ""
	}
	name, version, found := strings.Cut(ua[last+1:len(ua)-1], ";")
	if !found {
		return "", ""
	}
	// 紧跟产品版本的单个括号是环境描述，不依赖 OS/架构名称或其是否像版本号。
	// 已知产品名或环境/终端后的额外括号才声明客户端，版本合法性由对应版本门检查。
	_, prefixRest, _ := strings.Cut(strings.TrimSpace(ua[:last]), "/")
	if !strings.ContainsAny(prefixRest, " \t()") && codexClientNameKind(name) == "" && !isCodexCoreIntegrationName(name) {
		return "", ""
	}
	return strings.TrimSpace(name), strings.TrimSpace(version)
}

// parseCodexClientVersion 接受完整 SemVer，保留预发布/构建信息，不截取错误版本前缀。
func parseCodexClientVersion(value string) string {
	value = strings.TrimSpace(value)
	// x/mod 也接受 0.178 这类缩写；客户端准入要求完整三段，构建元数据不影响比较。
	withoutBuild, _, _ := strings.Cut(value, "+")
	if !semver.IsValid("v"+value) || semver.Canonical("v"+value) != "v"+withoutBuild {
		return ""
	}
	return value
}

// IsValidCodexClientVersion 让配置写入与请求识别共享完整 SemVer 规则。
func IsValidCodexClientVersion(value string) bool {
	return parseCodexClientVersion(value) != ""
}

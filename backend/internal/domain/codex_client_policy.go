package domain

// GroupCodexClientPolicy 定义分组内不同 Codex 客户端的版本门槛与额外准入，不依赖上游凭证或操作系统。
type GroupCodexClientPolicy struct {
	Mode                  string `json:"mode,omitempty"`           // inherit 使用统一默认，override 使用本组整套规则；空值兼容旧策略。
	MinCLIVersion         string `json:"min_cli_version"`          // CLI 及获准 app-server 的内核最低版本；空表示不设下限。
	MinDesktopVersion     string `json:"min_desktop_version"`      // 桌面 App 最低版本，不是 UA 首段的内核版本；空表示不设下限。
	AllowAppServerClients bool   `json:"allow_app_server_clients"` // 是否额外允许通过内核身份与指纹校验的扩展、SDK 和第三方客户端。
}

// CodexClientDefaults 定义所有继承分组共用的默认规则，不包含是否开启限制的开关。
type CodexClientDefaults struct {
	MinCLIVersion         string `json:"min_cli_version"`          // CLI 和获准 app-server 的内核最低版本；空表示不设下限。
	MinDesktopVersion     string `json:"min_desktop_version"`      // 桌面 App 最低版本；空表示不设下限。
	AllowAppServerClients bool   `json:"allow_app_server_clients"` // 继承分组是否额外允许通过引擎指纹校验的 app-server 客户端。
}

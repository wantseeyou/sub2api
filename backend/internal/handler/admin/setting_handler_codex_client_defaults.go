package admin

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// GetCodexClientDefaults 让分组管理只读当前默认规则，不必读取其他系统设置。
func (h *SettingHandler) GetCodexClientDefaults(c *gin.Context) {
	defaults, err := h.settingService.GetCodexClientDefaults(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, defaults)
}

// UpdateCodexClientDefaults 保存统一默认；此接口不接受或修改分组启用开关。
func (h *SettingHandler) UpdateCodexClientDefaults(c *gin.Context) {
	// 全量替换要求三项显式提交；nil 与 false/空版本不同，避免空正文意外清空规则。
	var request struct {
		MinCLIVersion         *string `json:"min_cli_version" binding:"required"`          // 允许空字符串，表示不设下限。
		MinDesktopVersion     *string `json:"min_desktop_version" binding:"required"`      // 桌面 App 下限，允许显式清空。
		AllowAppServerClients *bool   `json:"allow_app_server_clients" binding:"required"` // 必须明确提交允许或禁止。
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		response.BadRequest(c, "Invalid Codex client defaults")
		return
	}
	defaults, err := h.settingService.SetCodexClientDefaults(c.Request.Context(), service.CodexClientDefaults{
		MinCLIVersion: *request.MinCLIVersion, MinDesktopVersion: *request.MinDesktopVersion, AllowAppServerClients: *request.AllowAppServerClients,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, defaults)
}

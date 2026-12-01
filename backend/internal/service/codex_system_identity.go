package service

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// shouldNeutralizeCodexIdentity 仅豁免直连 Codex 授权账号的已知 ChatGPT 模型；未知模型与其他通道默认隔离。
func shouldNeutralizeCodexIdentity(account *Account, upstreamModel string) bool {
	return account == nil || !account.IsOpenAIOAuthLike() || !isKnownCodexIdentityModel(upstreamModel)
}

// isKnownCodexIdentityModel 复用明确模型目录和已知后缀，不把调度层的宽松别名兜底当作身份证明。
func isKnownCodexIdentityModel(model string) bool {
	model = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	if provider, rest, qualified := strings.Cut(model, "/"); qualified {
		if provider != "openai" && provider != "chatgpt" {
			return false
		}
		model = rest
	}
	if _, known := codexModelMap[model]; known {
		return true
	}
	for _, known := range openai.DefaultModels {
		if model == known.ID && !isOpenAIImageGenerationModel(model) {
			return true
		}
	}
	for _, known := range codexVersionModelPrefixes {
		if model == known.prefix {
			return true
		}
		if suffix, ok := strings.CutPrefix(model, known.prefix+"-"); ok &&
			(isKnownCodexModelSuffix(suffix) || suffix == "max" || suffix == "openai-compact") {
			return true
		}
	}
	switch model {
	case "o1", "o1-mini", "o1-preview", "o1-pro", "o3", "o3-mini", "o3-pro", "o4-mini":
		return true
	}
	return false
}

// normalizeCodexIdentityForUpstream 按实际通道隔离系统身份，只改发送副本，不改用户、助手和工具历史。
func normalizeCodexIdentityForUpstream(account *Account, body []byte, upstreamModel string) ([]byte, error) {
	if !shouldNeutralizeCodexIdentity(account, upstreamModel) {
		return body, nil
	}
	paths := []string{"instructions"}
	root := gjson.ParseBytes(body)
	if root.Get("type").String() == "session.update" {
		paths = append(paths, "session.instructions")
	}
	for _, field := range []string{"messages", "input"} {
		messages := root.Get(field)
		if !messages.IsArray() {
			continue
		}
		for i, message := range messages.Array() {
			role := message.Get("role").String()
			if role != "system" && role != "developer" {
				continue
			}
			if field == "input" {
				kind := message.Get("type").String()
				if kind != "" && kind != "message" {
					continue
				}
			}
			path := field + "." + strconv.Itoa(i) + ".content"
			content := message.Get("content")
			if content.Type == gjson.String {
				paths = append(paths, path)
				continue
			}
			if content.IsArray() {
				for j, part := range content.Array() {
					kind := part.Get("type").String()
					if kind == "text" || kind == "input_text" {
						paths = append(paths, path+"."+strconv.Itoa(j)+".text")
					}
				}
			}
		}
	}
	for _, path := range paths {
		value := gjson.GetBytes(body, path)
		if value.Type != gjson.String {
			continue
		}
		text := value.String()
		neutral := antigravity.NeutralizeCodexSystemIdentity(text)
		if neutral == text {
			continue
		}
		// SetBytes 不原地写入，避免当前账号的兼容处理污染后续换号尝试。
		var err error
		body, err = sjson.SetBytes(body, path, neutral)
		if err != nil {
			return nil, fmt.Errorf("normalize Codex system identity at %s: %w", path, err)
		}
	}
	return body, nil
}

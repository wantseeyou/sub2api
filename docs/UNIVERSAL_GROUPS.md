# 一个分组、一把 Key，按模型选择上游

客户端保持同一个 Base URL 和 API Key，只切换请求的 model。分组负责权限和计费；模型路由选择平台，各平台继续使用自己的账号调度和协议适配。

## 让已有 Key 继续使用

1. 在“分组管理”中编辑原分组，点击“改为通用分组”。
2. 阅读设置变更说明，继续编辑并核对价格和权限，再保存。
3. 在“账号管理”中，将需要的 OpenAI、Anthropic、Gemini、Grok 等账号绑定到这个通用分组。账号保留原来的平台和凭据类型。
4. 如果分组启用了模型白名单，主动加入需要开放的新模型；升级不会自动放宽原白名单。

升级沿用原分组 ID，不重新创建 Key，也不替换现有账号绑定。只有主动使用“从分组复制账号”时，原有绑定才会被源分组账号替换。

平台专属设置会按通用分组的能力归一化。升级确认框会提示停用 Claude Code 专属限制、账号过滤、批量生图、固定账号模型列表和分组利润控制等配置。单平台分组不升级时行为不变。

## 自定义模型用显式路由

“模型路由”可配置公开模型名、目标平台、上游模型名和入口协议，例如：

| 公开模型 | 目标平台 | 上游模型 | 入口 |
| --- | --- | --- | --- |
| team-google | Gemini | gemini-4-carbon-high | Responses |
| team-grok | Grok | grok-4.5 | Responses |

实际模型名以所用上游提供的目录为准。已知模型名可自动识别平台；账号的精确模型映射也能声明模型归属。多个平台提供同名模型或公开名无法识别时，使用显式路由确定目标，不把模型名前缀当成上游协议。

客户端使用同一把 Key 请求 team-google 或 team-grok，无须更换连接配置。路由先确定平台，再在该平台的可用账号中选择；不代表任意平台之间都能对同一个模型自动换号。

## 已覆盖的兼容路径

- Gemini 原生账号支持 HTTP Responses 和 SSE Responses，复用原有认证、推理参数转换、重试和计费处理。
- OpenAI Responses、Chat Completions 的系统身份仅按最终上游模型判断：明确识别的 GPT/ChatGPT 模型保留原文，不受账号平台、OAuth/SetupToken/API Key 或中转方式影响。非 GPT、未知别名和空模型继续隔离，不能仅因模型名包含 GPT/Codex 或未知别名被隐式归一化为 GPT 就放行。
- 隔离中和已知的 Codex CLI、Codex/GPT 开头身份句、人格块中的 As Codex 自称，以及正文中的直接模型身份声明，同时将桌面环境标题、运行于客户端的声明和该环境块中的品牌说明改为中性表述。追加的幂等身份规则不再包含客户端品牌；本机默认模型和历史自称不能证明本次实际模型。普通身份问题直接回答，不为推断身份读取配置；用户明确要求检查配置或执行任务时，仍正常使用工具。不强制自称 Grok、Gemini 或某个具体型号。非 GPT 或未知模型不会从这些系统声明中获知“正在 Codex 中运行”。
- 工具名、URI、模型标识、路径、操作能力、工作规则、引用和代码示例及用户/助手/工具历史保留；不对请求全文做品牌替换。已有 Responses WebSocket 的池化、透传及 HTTP 桥接路径逐轮应用同一身份规则，覆盖透传 session.update；仅切换模型或单轮覆盖模型但省略 instructions 时，从原始会话指令重新应用身份规则，显式覆盖和清空优先；只改当前目标的发送副本，重放和换号历史保留原文，切换到明确识别的 GPT 模型时仍保留原文。Gemini 的 OpenAI 兼容入口和 Antigravity 既有系统处理共用文本规则，原生 Gemini/Anthropic 入口不新增改写。
- Responses 的 namespace、custom 和客户端 tool_search 工具经转换后发送，并在响应中还原。工具调用结果需携带对应 call_id，后续请求带完整会话历史。
- Gemini Responses 保留 auto / none / required 和指定函数的工具选择约束；无效选择在访问上游前返回 400。
- Gemini 的 OpenAI 兼容入口在声明客户端函数时不同时发送原生 Google 搜索，避免不支持混合工具的上游返回 400。函数、namespace、custom、MCP 及名为 web_search 的客户端函数保留；单独的原生搜索在允许工具时保留；tool_choice: none 时移除原生搜索声明。此策略不改变原生 Gemini 和 Messages 入口。
- Grok 过滤 include 中不兼容的 output.encrypted_content，保留 reasoning.encrypted_content 和其他选项。
- Gemini 原有 Chat Completions 与 Messages 入口继续使用原路径。

Gemini Responses 不提供服务端历史存储，previous_response_id 请求会明确返回 400；使用完整 input 历史。此路径不新增 Gemini Responses WebSocket 或远程 compact 支持。Gemini Responses 生图请求（含映射到图片模型的别名）在访问上游前返回 400，请改用图片接口；被动声明 image_gen namespace 不视为实际生图请求。

上游返回 no_available_provider 表示该次请求没有合格 provider。接口、模型映射、凭据或 provider 状态仍需按上游日志检查；本地协议转换不等于上游已开放该模型或能力。

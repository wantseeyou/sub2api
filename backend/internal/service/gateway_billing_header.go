package service

import (
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// ccVersionInBillingRe matches the semver part of cc_version (X.Y.Z).
var ccVersionInBillingRe = regexp.MustCompile(`cc_version=\d+\.\d+\.\d+`)

var ccVersionWithFingerprintInBillingRe = regexp.MustCompile(`cc_version=\d+\.\d+\.\d+\.[0-9a-fA-F]{3}\b`)

var ccEntrypointInBillingRe = regexp.MustCompile(`cc_entrypoint=[^;\s]+`)

const claudeBillingSourceTextKey = "claude_billing_source_text"

// captureClaudeBillingSource 在任何网关改写前保存取样文本，同一请求的重试与账号切换复用该值。
func captureClaudeBillingSource(c *gin.Context, body []byte) {
	if c == nil {
		return
	}
	if _, exists := c.Get(claudeBillingSourceTextKey); !exists {
		c.Set(claudeBillingSourceTextKey, extractFirstUserText(body))
	}
}

// effectiveBillingUserAgent 让所有 OAuth 请求的 billing 与固定出站 UA 同源。
func effectiveBillingUserAgent(userAgent, tokenType string) string {
	if tokenType != "oauth" {
		return ""
	}
	return userAgent
}

// syncBillingHeaderVersion 同步 billing 的版本、后缀和 cli 入口，保留其他条件字段。
func syncBillingHeaderVersion(body []byte, userAgent string, c *gin.Context) []byte {
	version := ExtractCLIVersion(userAgent)
	if version == "" {
		return body
	}

	systemResult := parseRawJSONView(body).Get("system")
	if !systemResult.Exists() || !systemResult.IsArray() {
		return body
	}

	replacement := "cc_version=" + version
	// The fingerprint depends only on the original messages and version, so it
	// is the same for every billing block. Compute it lazily, at most once.
	fingerprintedReplacement := ""
	var edits []jsonSpanEdit
	systemResult.ForEach(func(_, item gjson.Result) bool {
		text := item.Get("text")
		if text.Exists() && text.Type == gjson.String &&
			strings.HasPrefix(text.String(), "x-anthropic-billing-header") {
			if fingerprintedReplacement == "" {
				firstText := extractFirstUserText(body)
				if c != nil {
					if saved, exists := c.Get(claudeBillingSourceTextKey); exists {
						if originalText, ok := saved.(string); ok {
							firstText = originalText
						}
					}
				}
				fingerprintedReplacement = replacement + "." + computeClaudeCodeFingerprintFromText(firstText, version)
			}
			newText := ccVersionWithFingerprintInBillingRe.ReplaceAllString(text.String(), fingerprintedReplacement)
			newText = ccVersionInBillingRe.ReplaceAllString(newText, replacement)
			newText = ccEntrypointInBillingRe.ReplaceAllString(newText, "cc_entrypoint=cli")
			if newText != text.String() {
				if edit, ok := newJSONSpanEdit(text, string(appendSJSONString(nil, newText))); ok {
					edits = append(edits, edit)
				}
			}
		}
		return true
	})
	if out, ok := applyJSONSpanEdits(body, edits); ok {
		return out
	}
	return body
}

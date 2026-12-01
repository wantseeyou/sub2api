//go:build unit

package service

import (
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"testing"
)

// TestGrokResponsesIncludeCompatibility 验证只移除不兼容的输出回放选项，保留推理回放和其他字段。
func TestGrokResponsesIncludeCompatibility(t *testing.T) {
	cases := []struct {
		name string // 场景名称。
		body string // 客户端请求。
		want string // 预期 include；空字符串表示省略该字段。
	}{
		{name: "mixed", body: `{"model":"grok-4.5","input":"hi","include":["reasoning.encrypted_content","output.encrypted_content","web_search_call.action.sources"]}`, want: `["reasoning.encrypted_content","web_search_call.action.sources"]`},
		{name: "output only", body: `{"model":"grok-4.5","input":"hi","include":["output.encrypted_content"]}`},
		{name: "duplicates", body: `{"model":"grok-4.5","input":"hi","include":["output.encrypted_content","reasoning.encrypted_content","output.encrypted_content"]}`, want: `["reasoning.encrypted_content"]`},
		{name: "supported unchanged", body: `{"model":"grok-4.5","input":"hi","include":["reasoning.encrypted_content"]}`, want: `["reasoning.encrypted_content"]`},
		{name: "missing", body: `{"model":"grok-4.5","input":"hi"}`},
		{name: "empty array", body: `{"model":"grok-4.5","input":"hi","include":[]}`, want: `[]`},
		{name: "invalid type remains visible", body: `{"model":"grok-4.5","input":"hi","include":"output.encrypted_content"}`, want: `"output.encrypted_content"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			patched, _, err := patchGrokResponsesBodyWithClientTools(body, "grok-4.5")
			require.NoError(t, err)
			require.Equal(t, tc.body, string(body), "重试和计费需要保留原请求")
			include := gjson.GetBytes(patched, "include")
			if tc.want == "" {
				require.False(t, include.Exists())
			} else {
				require.JSONEq(t, tc.want, include.Raw)
			}
			require.Equal(t, "hi", gjson.GetBytes(patched, "input").String())
			second, _, err := patchGrokResponsesBodyWithClientTools(patched, "grok-4.5")
			require.NoError(t, err)
			require.JSONEq(t, string(patched), string(second))
		})
	}
}

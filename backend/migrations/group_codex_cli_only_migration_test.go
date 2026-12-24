//go:build unit

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMigration254AddsOptInGroupCodexRestriction 验证迁移可重复执行、默认关闭且不改写旧账号或分组策略。
func TestMigration254AddsOptInGroupCodexRestriction(t *testing.T) {
	content, err := FS.ReadFile("254_group_codex_cli_only.sql")
	require.NoError(t, err)
	sql := string(content)
	require.Contains(t, sql, "SET LOCAL lock_timeout")
	require.Contains(t, sql, "ADD COLUMN IF NOT EXISTS codex_cli_only BOOLEAN NOT NULL DEFAULT FALSE")
	require.NotContains(t, sql, "UPDATE groups")
	require.NotContains(t, sql, "UPDATE accounts")
}

// TestMigration255AddsIndependentCodexPolicy 验证策略 JSON 默认不额外放行，迁移不重写历史账号或分组。
func TestMigration255AddsIndependentCodexPolicy(t *testing.T) {
	content, err := FS.ReadFile("255_group_codex_client_policy.sql")
	require.NoError(t, err)
	sql := string(content)
	require.Contains(t, sql, "ADD COLUMN IF NOT EXISTS codex_client_policy JSONB NOT NULL DEFAULT '{}'::jsonb")
	require.Contains(t, sql, "SET LOCAL lock_timeout")
	require.NotContains(t, sql, "UPDATE groups")
	require.NotContains(t, sql, "UPDATE accounts")
}

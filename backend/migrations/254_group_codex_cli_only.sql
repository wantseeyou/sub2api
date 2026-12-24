-- 新增分组准入开关，不从旧账号配置推断策略，避免扩大既有分组的限制范围。
SET LOCAL lock_timeout = '5s';

ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS codex_cli_only BOOLEAN NOT NULL DEFAULT FALSE;

COMMENT ON COLUMN groups.codex_cli_only IS
    '仅允许 Codex CLI 和桌面版；在账号调度前校验，适用于 OAuth 与 API Key 上游账号';

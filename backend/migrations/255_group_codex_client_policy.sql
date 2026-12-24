-- 默认不限制版本、不额外放行 app-server，保留原分组开关的准入范围。
SET LOCAL lock_timeout = '5s';

ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS codex_client_policy JSONB NOT NULL DEFAULT '{}'::jsonb;

COMMENT ON COLUMN groups.codex_client_policy IS
    '分组 Codex 客户端策略：CLI 内核最低版本、桌面 App 最低版本与 app-server 放行';

COMMENT ON COLUMN groups.codex_cli_only IS
    '启用分组 Codex 客户端准入，默认允许 CLI/桌面，额外权限由 codex_client_policy 控制';

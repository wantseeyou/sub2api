import type { GroupCodexClientPolicy } from '@/types'

// createCodexClientPolicy 为旧响应和新建草稿补齐默认值，并隔离表单与原分组对象。
export function createCodexClientPolicy(value?: Partial<GroupCodexClientPolicy> | null): GroupCodexClientPolicy {
  return {
    mode: value?.mode ?? (value?.min_cli_version || value?.min_desktop_version || value?.allow_app_server_clients ? 'override' : 'inherit'),
    min_cli_version: value?.min_cli_version ?? '',
    min_desktop_version: value?.min_desktop_version ?? '',
    allow_app_server_clients: value?.allow_app_server_clients ?? false,
  }
}

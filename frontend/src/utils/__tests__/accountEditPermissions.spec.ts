import { describe, expect, it } from 'vitest'
import { buildAccountRolePatch } from '../accountEditPermissions'

describe('上游分组同步权限', () => {
  it.each([
    { permissions: ['accounts.update'], expected: {} },
    { permissions: ['accounts.test'], expected: {} },
    { permissions: ['accounts.update', 'accounts.test'], expected: { upstream_billing_group_sync_enabled: true } }
  ])('仅编辑和探测均获授权时提交同步设置：$permissions', ({ permissions, expected }) => {
    expect(buildAccountRolePatch(
      { upstream_billing_group_sync_enabled: false },
      { upstream_billing_group_sync_enabled: true },
      permission => permissions.includes(permission)
    )).toEqual(expected)
  })
})

describe('Ollama 账号角色补丁权限', () => {
  it.each([
    { permissions: ['accounts.configuration'], expected: {} },
    { permissions: ['accounts.models.write'], expected: { extra: { allowed_models: ['qwen3.5:397b'] } } }
  ])('旧白名单写入只接受模型权限：$permissions', ({ permissions, expected }) => {
    expect(buildAccountRolePatch(
      { extra: {} },
      { extra: { allowed_models: ['qwen3.5:397b'] } },
      permission => permissions.includes(permission)
    )).toEqual(expected)
  })

  it.each([
    { permissions: ['accounts.configuration'], expected: {} },
    { permissions: ['accounts.models.write'], expected: { extra: { allowed_models: null } } }
  ])('旧白名单删除只接受模型权限：$permissions', ({ permissions, expected }) => {
    expect(buildAccountRolePatch(
      { extra: { allowed_models: ['qwen3.5:397b'] } },
      { extra: {} },
      permission => permissions.includes(permission)
    )).toEqual(expected)
  })

  it('配置角色切回旧模式时显式删除月度额度', () => {
    expect(buildAccountRolePatch(
      { credentials: { account_mode: 'ollama_credits', monthly_credit_usd: 60 } },
      { credentials: { account_mode: 'ollama_legacy' } },
      permission => permission === 'accounts.configuration'
    )).toEqual({ credentials: { account_mode: 'ollama_legacy', monthly_credit_usd: null } })
  })
})

describe('OpenAI 中转档位配置角色补丁', () => {
  it.each([
    { permissions: ['accounts.update'], expected: {} },
    { permissions: ['accounts.configuration'], expected: { extra: { openai_ignore_default_service_tier_downgrade: null } } }
  ])('关闭中转档位选项只允许配置角色显式删除：$permissions', ({ permissions, expected }) => {
    expect(buildAccountRolePatch(
      { extra: { openai_ignore_default_service_tier_downgrade: true } },
      { extra: {} },
      permission => permissions.includes(permission)
    )).toEqual(expected)
  })
})

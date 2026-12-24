import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import CodexClientPolicyFields from '../CodexClientPolicyFields.vue'
import { createCodexClientPolicy } from '@/views/admin/groupsCodexClientPolicy'

vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))

describe('CodexClientPolicyFields', () => {
  it('inherits by default, displays updated defaults and retains the override draft', async () => {
    const policy = createCodexClientPolicy({ mode: 'inherit', min_cli_version: '0.175.0' })
    const wrapper = mount(CodexClientPolicyFields, { props: { enabled: true, modelValue: policy, idPrefix: 'edit', defaults: { min_cli_version: '0.179.0', min_desktop_version: '26.1223.1', allow_app_server_clients: false } } })
    expect(createCodexClientPolicy().mode).toBe('inherit')
    expect(createCodexClientPolicy({ min_cli_version: '0.175.0' }).mode).toBe('override')
    expect(wrapper.get('[data-testid="edit-codex-inherited-rules"]').text()).toContain('0.179.0')
    expect(wrapper.find('[data-testid="edit-codex-min-cli-version"]').exists()).toBe(false)
    await wrapper.setProps({ defaults: { min_cli_version: '0.180.0', min_desktop_version: '', allow_app_server_clients: true } })
    expect(wrapper.get('[data-testid="edit-codex-inherited-rules"]').text()).toContain('0.180.0')
    await wrapper.get('[data-testid="edit-codex-policy-mode"]').setValue('override')
    expect(wrapper.emitted('update:modelValue')?.[0]?.[0]).toEqual({ ...policy, mode: 'override' })
    await wrapper.setProps({ modelValue: { ...policy, mode: 'override' } })
    expect(wrapper.get<HTMLInputElement>('[data-testid="edit-codex-min-cli-version"]').element.value).toBe('0.175.0')
    expect(wrapper.emitted('update:enabled')).toBeUndefined()
  })
  it('hides inactive settings without clearing the stored policy', () => {
    const policy = createCodexClientPolicy({ min_cli_version: '0.178.0', min_desktop_version: '26.1223.1', allow_app_server_clients: true })
    const wrapper = mount(CodexClientPolicyFields, { props: { enabled: false, modelValue: policy, idPrefix: 'edit' } })
    expect(wrapper.find('[data-testid="edit-codex-min-cli-version"]').exists()).toBe(false)
    expect(policy.min_cli_version).toBe('0.178.0')
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
  })

  it('updates the CLI and Desktop minimum independently and enables app-server explicitly', async () => {
    const policy = createCodexClientPolicy({ mode: "override" })
    const wrapper = mount(CodexClientPolicyFields, { props: { enabled: true, modelValue: policy, idPrefix: 'create' } })
    await wrapper.get('[data-testid="create-codex-min-cli-version"]').setValue('0.178.0')
    expect(wrapper.emitted('update:modelValue')?.[0]?.[0]).toEqual({ ...policy, min_cli_version: '0.178.0' })
    await wrapper.setProps({ modelValue: { ...policy, min_cli_version: '0.178.0' } })
    await wrapper.get('[data-testid="create-codex-min-desktop-version"]').setValue('26.1223.1')
    expect(wrapper.emitted('update:modelValue')?.[1]?.[0]).toEqual({ ...policy, min_cli_version: '0.178.0', min_desktop_version: '26.1223.1' })
    await wrapper.get('[data-testid="create-codex-allow-app-server"]').trigger('click')
    expect(wrapper.emitted('update:modelValue')?.[2]?.[0]).toEqual({ ...policy, min_cli_version: '0.178.0', allow_app_server_clients: true })
    expect(policy).toEqual(createCodexClientPolicy({ mode: "override" }))
  })
})

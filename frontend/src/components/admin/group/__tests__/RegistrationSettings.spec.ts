import { flushPromises, mount } from '@vue/test-utils'
import { expect, it, vi } from 'vitest'
import RegistrationSettings from '../RegistrationSettings.vue'

const updateSettings = vi.hoisted(() => vi.fn())
vi.mock('@/api/admin', () => ({
  adminAPI: {
    settings: { getSettings: async () => ({ registration_group_ids: [9] }), updateSettings },
    groups: {
      getAll: async () => [
        { id: 1, name: '研发', is_exclusive: true, status: 'active', subscription_type: 'standard' },
        { id: 2, name: '设计', status: 'active', subscription_type: 'standard' },
        { id: 9, name: '已停用', status: 'inactive', subscription_type: 'standard' },
        { id: 10, name: '订阅', status: 'active', subscription_type: 'subscription' }
      ]
    }
  }
}))
vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ fetchPublicSettings: vi.fn(), showSuccess: vi.fn(), showError: vi.fn() })
}))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))

it('允许勾选多个有效标准组，默认需要审核且只写入注册选组配置', async () => {
  const wrapper = mount(RegistrationSettings, {
    global: {
      directives: { permission: {} },
      stubs: { BaseDialog: { props: ['show'], template: '<section v-if="show"><slot/><slot name="footer"/></section>' } }
    }
  })
  await wrapper.get('button').trigger('click')
  await flushPromises()
  expect(wrapper.findAll('[role=switch]')).toHaveLength(1)
  await wrapper.get('[role=switch]').trigger('click')
  expect(wrapper.get('.btn-primary').attributes('disabled')).toBeDefined()
  const boxes = wrapper.findAll('input')
  expect(boxes).toHaveLength(2)
  await boxes[0].setValue(true)
  await boxes[1].setValue(true)
  await wrapper.get('.btn-primary').trigger('click')
  expect(updateSettings).toHaveBeenCalledWith({
    registration_group_enabled: true,
    registration_group_ids: [1, 2],
    registration_auto_activate: false
  })
  wrapper.unmount()
})

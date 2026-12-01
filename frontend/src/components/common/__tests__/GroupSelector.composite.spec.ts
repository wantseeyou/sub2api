import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import type { Group, GroupPlatform } from '@/types'
import GroupSelector from '../GroupSelector.vue'

vi.mock('@/stores', () => ({ useAuthStore: () => ({ isSimpleMode: false }) }))
vi.mock('vue-i18n', async importOriginal => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string) => key }),
}))

describe('universal group account bindings', () => {
  it.each<GroupPlatform>(['openai', 'anthropic', 'gemini', 'grok', 'antigravity'])(
    'allows a %s account to select the same universal group', async platform => {
      const groups = [
        { id: 1, name: 'single platform', platform },
        { id: 42, name: 'universal', platform: 'composite' },
      ] as Group[]
      const wrapper = mount(GroupSelector, {
        props: { modelValue: [], platform, groups },
        global: { stubs: { GroupBadge: { props: ['name'], template: '<span>{{ name }}</span>' }, Icon: true } },
      })
      const universal = wrapper.get('input[value="42"]')
      await universal.setValue(true)
      expect(wrapper.emitted('update:modelValue')?.[0]).toEqual([[42]])
      wrapper.unmount()
    },
  )
})

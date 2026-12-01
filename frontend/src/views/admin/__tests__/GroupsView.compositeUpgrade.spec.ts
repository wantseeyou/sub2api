import { defineComponent, h } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { AdminGroup } from '@/types'
import GroupsView from '../GroupsView.vue'

const mocks = vi.hoisted(() => ({
  list: vi.fn(), update: vi.fn(), candidates: vi.fn(),
  auth: { isSimpleMode: false },
}))
vi.mock('@/api/admin', () => ({ adminAPI: {
  groups: {
    list: mocks.list, update: mocks.update, getModelAllowlistCandidates: mocks.candidates,
    getUsageSummary: vi.fn().mockResolvedValue([]), getCapacitySummary: vi.fn().mockResolvedValue([]),
    getLiveCapability: vi.fn().mockResolvedValue({ supported: false }),
  },
  accounts: { list: vi.fn().mockResolvedValue({ items: [] }), getById: vi.fn() },
}}))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => mocks.auth }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError: vi.fn(), showSuccess: vi.fn() }) }))
vi.mock('@/stores/onboarding', () => ({ useOnboardingStore: () => ({ isCurrentStep: () => false }) }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string) => key }),
}))

const Dialog = defineComponent({
  props: ['show'],
  template: '<div v-if="show"><slot /><slot name="footer" /></div>',
})
const Field = defineComponent({
  setup(_, { expose }) {
    expose({ validate: () => true, resetValidation: () => undefined })
    return () => h('div')
  },
})

// openGroup 用隔离接口数据打开真实分组编辑表单，不连接共享数据库。
async function openGroup(platform: AdminGroup['platform'] = 'openai') {
  const group = {
    id: 42, name: 'Existing group', description: '', platform, rate_multiplier: 1.5,
    is_exclusive: false, status: 'active', subscription_type: 'standard',
    daily_limit_usd: 10, weekly_limit_usd: 40, monthly_limit_usd: 100,
    model_allowlist: { enabled: true, models: ['gpt-5', 'grok-4.5'] },
    claude_code_only: platform === 'anthropic', account_count: 2,
  } as AdminGroup
  mocks.list.mockResolvedValue({ items: [group], total: 1, page: 1, page_size: 20, pages: 1 })
  const wrapper = mount(GroupsView, { global: {
    plugins: [createPinia()],
    directives: { permission: {} },
    stubs: {
      AppLayout: { template: '<main><slot /></main>' },
      TablePageLayout: { template: '<section><slot name="filters" /><slot name="table" /></section>' },
      DataTable: { props: ['data'], template: '<div><div v-for="row in data"><slot name="cell-actions" :row="row" /></div></div>' },
      BaseDialog: Dialog, Select: true, Pagination: true, Icon: true, PlatformIcon: true,
      GroupCapacityBadge: true, GroupRateMultipliersModal: true, GroupRPMOverridesModal: true,
      ReasoningEffortPolicyFields: Field, CodexManifestAccountsField: Field, PricingEntryCard: true,
      VueDraggable: true,
    },
  } })
  await flushPromises()
  await wrapper.findAll('button').find(button => button.text().includes('common.edit'))!.trigger('click')
  await flushPromises()
  return wrapper
}

// confirmUpgrade 仅确认编辑草稿的升级，真正更新仍由表单保存触发。
async function confirmUpgrade(wrapper: Awaited<ReturnType<typeof openGroup>>) {
  await wrapper.get('[data-testid="upgrade-group-composite"]').trigger('click')
  await wrapper.findAll('button').find(button => button.text() === 'admin.groups.compositeUpgrade.confirm')!.trigger('click')
  await flushPromises()
}

beforeEach(() => {
  vi.clearAllMocks()
  localStorage.clear()
  mocks.auth.isSimpleMode = false
  mocks.candidates.mockResolvedValue(['gpt-5', 'grok-4.5', 'gemini-4-carbon-high'])
  mocks.update.mockResolvedValue({})
})

describe('existing group universal upgrade', () => {
  it.each(['openai', 'anthropic', 'gemini', 'grok', 'antigravity'] as const)(
    'keeps the group identity, quota, and model permissions when upgrading %s', async platform => {
      const wrapper = await openGroup(platform)
      await confirmUpgrade(wrapper)
      expect(mocks.update).not.toHaveBeenCalled()
      await wrapper.get('#edit-group-form').trigger('submit')
      await flushPromises()
      expect(mocks.update).toHaveBeenCalledWith(42, expect.objectContaining({
        platform: 'composite', rate_multiplier: 1.5,
        daily_limit_usd: 10, weekly_limit_usd: 40, monthly_limit_usd: 100,
        model_allowlist: { enabled: true, models: ['gpt-5', 'grok-4.5'] },
        claude_code_only: false, allow_messages_dispatch: true,
        copy_accounts_from_group_ids: [],
      }))
      wrapper.unmount()
    },
  )

  it('does not change a single-platform group when upgrade confirmation is canceled', async () => {
    const wrapper = await openGroup()
    await wrapper.get('[data-testid="upgrade-group-composite"]').trigger('click')
    const cancelButtons = wrapper.findAll('button').filter(button => button.text() === 'common.cancel')
    await cancelButtons[cancelButtons.length - 1].trigger('click')
    await wrapper.get('#edit-group-form').trigger('submit')
    await flushPromises()
    expect(mocks.update).toHaveBeenCalledWith(42, expect.objectContaining({ platform: 'openai' }))
    wrapper.unmount()
  })

  it('does not offer conversion in simple mode or for an existing universal group', async () => {
    mocks.auth.isSimpleMode = true
    let wrapper = await openGroup()
    expect(wrapper.find('[data-testid="upgrade-group-composite"]').exists()).toBe(false)
    wrapper.unmount()
    mocks.auth.isSimpleMode = false
    wrapper = await openGroup('composite')
    expect(wrapper.find('[data-testid="upgrade-group-composite"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

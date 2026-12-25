import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import RegisterView from '@/views/auth/RegisterView.vue'

const {
  getPublicSettingsMock,
  registerMock,
  showErrorMock,
  pushMock,
  verifyActionMock,
  appStoreMock
} = vi.hoisted(() => ({
  getPublicSettingsMock: vi.fn(),
  registerMock: vi.fn(),
  showErrorMock: vi.fn(),
  pushMock: vi.fn(),
  verifyActionMock: vi.fn(),
  appStoreMock: {
    cachedPublicSettings: null as { promo_code_enabled?: boolean } | null,
    showError: (...args: unknown[]) => showErrorMock(...args),
    showSuccess: vi.fn(),
    showWarning: vi.fn()
  }
}))

const publicSettings = {
  registration_enabled: true,
  email_verify_enabled: false,
  promo_code_enabled: false,
  invitation_code_enabled: false,
  affiliate_enabled: true,
  turnstile_enabled: true,
  turnstile_site_key: 'site-key',
  site_name: 'Sub2API',
  registration_email_suffix_whitelist: [],
  linuxdo_oauth_enabled: false,
  wechat_oauth_enabled: false,
  oidc_oauth_enabled: false,
  github_oauth_enabled: false,
  google_oauth_enabled: false
}

vi.mock('vue-router', () => ({
  useRouter: () => ({ push: pushMock }),
  useRoute: () => ({ query: {} })
}))

vi.mock('vue-i18n', () => ({
  createI18n: () => ({
    global: {
      t: (key: string) => key
    }
  }),
  useI18n: () => ({
    t: (key: string) =>
      key === 'auth.emailDomainRegistrationLimit'
        ? '该邮箱域名无法注册新账户。请使用主流邮箱注册；如需使用企业邮箱，请联系客服添加域名白名单。'
        : key,
    locale: { value: 'en' }
  })
}))

vi.mock('@/stores', () => ({
  useAuthStore: () => ({ register: (...args: unknown[]) => registerMock(...args) }),
  useAppStore: () => appStoreMock
}))

vi.mock('@/api/auth', async () => {
  const actual = await vi.importActual<typeof import('@/api/auth')>('@/api/auth')
  return {
    ...actual,
    getPublicSettings: (...args: unknown[]) => getPublicSettingsMock(...args)
  }
})

function mountRegister() {
  return mount(RegisterView, {
    global: {
      stubs: {
        AuthLayout: { template: '<div><slot /><slot name="footer" /></div>' },
        Icon: true,
        TurnstileWidget: {
          template: '<div data-testid="turnstile-widget" />',
          methods: { verifyAction: verifyActionMock, reset: vi.fn() }
        },
        LoginAgreementPrompt: true,
        EmailOAuthButtons: true,
        LinuxDoOAuthSection: true,
        WechatOAuthSection: true,
        OidcOAuthSection: true,
        RouterLink: true,
        teleport: true
      }
    }
  })
}

describe('RegisterView', () => {
  beforeEach(() => {
    getPublicSettingsMock.mockReset()
    registerMock.mockReset()
    showErrorMock.mockReset()
    pushMock.mockReset()
    verifyActionMock.mockReset()
    appStoreMock.cachedPublicSettings = null
    sessionStorage.removeItem('register_data')
    verifyActionMock.mockResolvedValue({ token: 'ticket', randstr: 'randstr' })
    getPublicSettingsMock.mockResolvedValue(publicSettings)
    registerMock.mockResolvedValue({})
  })

  // 填好通用字段，保留真实下拉组件和表单提交流程。
  async function prepareRegistration(settings: Record<string, unknown>, email = 'user@example.com') {
    getPublicSettingsMock.mockResolvedValueOnce({ ...publicSettings, turnstile_enabled: false, ...settings })
    const wrapper = mountRegister()
    await flushPromises()
    await wrapper.get('#email').setValue(email)
    await wrapper.get('#password').setValue('secret-123')
    await wrapper.get('#confirmPassword').setValue('secret-123')
    return wrapper
  }

  const groupSettings = {
    registration_group_enabled: true,
    registration_groups: [{ id: 12, name: '专属组' }, { id: 25, name: '科研组' }]
  }
  const suffixSettings = {
    registration_email_dropdown: true,
    registration_email_suffix_whitelist: ['@example.com', '*.edu.cn', 'example.com']
  }

  it('选组注册强制填写姓名和单个分组，分组失效后允许更换并等待审核', async () => {
    const wrapper = await prepareRegistration(groupSettings)
    await wrapper.get('#username').setValue('   ')
    await wrapper.get('form').trigger('submit')
    expect(wrapper.text()).toContain('auth.usernameRequired')
    expect(wrapper.get('#registration-group').classes()).toContain('select-trigger-error')
    await wrapper.get('#username').setValue(' 张三 ')
    await wrapper.get('form').trigger('submit')
    expect(registerMock).not.toHaveBeenCalled()

    await wrapper.get('#registration-group').trigger('click')
    await wrapper.get('[role=option]').trigger('click')
    await flushPromises()
    registerMock.mockRejectedValueOnce({ reason: 'REGISTRATION_GROUP_INVALID' })
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(wrapper.text()).toContain('auth.registrationGroupInvalid')
    await wrapper.get('#registration-group').trigger('click')
    const options = wrapper.findAll('[role=option]')
    expect(options).toHaveLength(1)
    expect(options[0].text()).toContain('科研组')
    await options[0].trigger('click')
    await flushPromises()
    registerMock.mockResolvedValueOnce(null)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(registerMock).toHaveBeenLastCalledWith(expect.objectContaining({ username: '张三', group_ids: [25] }))
    expect(appStoreMock.showSuccess).toHaveBeenCalledWith('auth.registrationPending')
    expect(pushMock.mock.calls).toEqual([['/login']])
    wrapper.unmount()
  })

  it('开启选组但没有可用分组时不能退回普通注册', async () => {
    const wrapper = await prepareRegistration({ registration_group_enabled: true, registration_groups: [] })
    await wrapper.get('#username').setValue('张三')
    await wrapper.get('form').trigger('submit')
    expect(wrapper.text()).toContain('auth.noRegistrationGroup')
    expect(registerMock).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('关闭下拉时仍按白名单限制完整邮箱', async () => {
    const wrapper = await prepareRegistration({ ...suffixSettings, registration_email_dropdown: false }, 'user')
    expect(wrapper.find('#email-suffix').exists()).toBe(false)
    await wrapper.get('#email').setValue('user@invalid.com')
    await wrapper.get('form').trigger('submit')
    expect(wrapper.text()).toContain('auth.emailSuffixNotAllowedWithAllowed')
    expect(registerMock).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('仅显示去重的精确后缀，选组和完整邮箱传递给验证页', async () => {
    const wrapper = await prepareRegistration({ ...suffixSettings, ...groupSettings, email_verify_enabled: true }, 'user')
    await wrapper.get('#username').setValue('张三')
    await wrapper.get('#registration-group').trigger('click')
    await wrapper.get('[role=option]').trigger('click')
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    expect(wrapper.text()).toContain('auth.chooseEmailSuffix')
    expect(pushMock).not.toHaveBeenCalled()
    await wrapper.get('#email-suffix').trigger('click')
    const options = wrapper.findAll('[role=option]')
    expect(options).toHaveLength(1)
    expect(options[0].text()).toContain('@example.com')
    await options[0].trigger('click')
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(JSON.parse(sessionStorage.getItem('register_data')!)).toMatchObject({
      email: 'user@example.com', group_ids: [12], username: '张三'
    })
    expect(pushMock).toHaveBeenCalledWith('/email-verify')
    wrapper.unmount()
  })

  it('普通注册可直接输入通配域名地址，按开关和 UTF-8 字节数校验用户名', async () => {
    const wrapper = await prepareRegistration({ ...suffixSettings, registration_username_required: true }, 'user@uni.edu.cn')
    expect(wrapper.find('#email-suffix').exists()).toBe(false)
    expect(wrapper.find('#registration-group').exists()).toBe(false)
    await wrapper.get('form').trigger('submit')
    expect(wrapper.text()).toContain('auth.usernameRequired')
    await wrapper.get('#username').setValue('张'.repeat(34))
    await wrapper.get('form').trigger('submit')
    expect(wrapper.text()).toContain('auth.usernameInvalid')
    expect(registerMock).not.toHaveBeenCalled()
    const username = '张'.repeat(33) + 'a'
    await wrapper.get('#username').setValue(username)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(registerMock).toHaveBeenCalledWith(expect.objectContaining({ username, email: 'user@uni.edu.cn' }))
    expect(pushMock).toHaveBeenCalledWith('/dashboard')
    wrapper.unmount()
  })

  it.each([{ domains: [] }, { domains: ['*.edu.cn'] }])('没有精确域名时仅显示原有邮箱字段：$domains', async ({ domains }) => {
    const wrapper = await prepareRegistration({ registration_email_dropdown: true, registration_email_suffix_whitelist: domains }, 'user')
    expect(wrapper.get('#email').attributes('type')).toBe('email')
    expect(wrapper.find('#email-suffix').exists()).toBe(false)
    expect(wrapper.find('#username').exists()).toBe(false)
    wrapper.unmount()
  })

  it('does not flash the promo-code field before disabled settings finish loading', async () => {
    let resolveSettings!: (settings: typeof publicSettings) => void
    getPublicSettingsMock.mockReturnValueOnce(
      new Promise<typeof publicSettings>((resolve) => {
        resolveSettings = resolve
      })
    )

    const wrapper = mountRegister()

    expect(wrapper.find('#promo_code').exists()).toBe(false)

    resolveSettings(publicSettings)
    await flushPromises()

    expect(wrapper.find('#promo_code').exists()).toBe(false)
  })

  it('uses injected public settings to show an enabled promo-code field on first render', () => {
    appStoreMock.cachedPublicSettings = { promo_code_enabled: true }
    getPublicSettingsMock.mockReturnValueOnce(new Promise(() => {}))

    const wrapper = mountRegister()

    expect(wrapper.find('#promo_code').exists()).toBe(true)
  })

  it.each([
    ['', 'auth.confirmPasswordRequired'],
    ['different-password', 'auth.passwordsDoNotMatch']
  ])('blocks invalid confirmation %j before captcha and allows correction', async (confirmation, error) => {
    getPublicSettingsMock.mockResolvedValueOnce({
      ...publicSettings,
      turnstile_enabled: false,
      tencent_captcha_enabled: true,
      tencent_captcha_app_id: 'app-id'
    })
    const wrapper = mountRegister()
    await flushPromises()
    await wrapper.get('#email').setValue('user@example.com')
    await wrapper.get('#password').setValue('secret-123')
    await wrapper.get('#confirmPassword').setValue(confirmation)
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(showErrorMock).toHaveBeenCalledWith(error)
    expect(wrapper.get('#confirmPassword').classes()).toContain('input-error')
    expect(registerMock).not.toHaveBeenCalled()
    expect(verifyActionMock).not.toHaveBeenCalled()
    expect(pushMock).not.toHaveBeenCalled()
    expect(sessionStorage.getItem('register_data')).toBeNull()

    await wrapper.get('#confirmPassword').setValue('secret-123')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(wrapper.get('#confirmPassword').classes()).not.toContain('input-error')
    expect(verifyActionMock).toHaveBeenCalledOnce()
    expect(registerMock).toHaveBeenCalledWith({
      email: 'user@example.com',
      password: 'secret-123',
      turnstile_token: undefined,
      tencent_captcha_ticket: 'ticket',
      tencent_captcha_randstr: 'randstr',
      promo_code: undefined,
      invitation_code: undefined
    })
    expect(pushMock).toHaveBeenCalledWith('/dashboard')
  })

  it('requires matching confirmation before storing only the registration fields for email verification', async () => {
    getPublicSettingsMock.mockResolvedValueOnce({
      ...publicSettings,
      turnstile_enabled: false,
      email_verify_enabled: true
    })
    const wrapper = mountRegister()
    await flushPromises()
    await wrapper.get('#email').setValue('user@example.com')
    await wrapper.get('#password').setValue('secret-123')
    await wrapper.get('#confirmPassword').setValue('different-password')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(sessionStorage.getItem('register_data')).toBeNull()
    expect(pushMock).not.toHaveBeenCalled()

    await wrapper.get('#confirmPassword').setValue('secret-123')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(JSON.parse(sessionStorage.getItem('register_data')!)).toEqual({
      email: 'user@example.com',
      password: 'secret-123'
    })
    expect(pushMock).toHaveBeenCalledWith('/email-verify')
    expect(registerMock).not.toHaveBeenCalled()
  })

  it('keeps the optional affiliate invitation field before Turnstile', async () => {
    const wrapper = mountRegister()
    await flushPromises()

    const invitationField = wrapper.get('[data-testid="affiliate-invitation-field"]')
    const turnstile = wrapper.get('[data-testid="registration-turnstile"]')

    expect(invitationField.get('input').attributes('id')).toBe('affiliate_code')
    expect(invitationField.text()).toContain('common.optional')
    expect(
      invitationField.element.compareDocumentPosition(turnstile.element) &
        Node.DOCUMENT_POSITION_FOLLOWING
    ).toBeTruthy()
  })

  it('uses the mandatory invitation field without duplicating the affiliate field', async () => {
    getPublicSettingsMock.mockResolvedValueOnce({
      ...publicSettings,
      invitation_code_enabled: true
    })

    const wrapper = mountRegister()
    await flushPromises()

    expect(wrapper.find('[data-testid="affiliate-invitation-field"]').exists()).toBe(false)
    expect(wrapper.get('#invitation_code').exists()).toBe(true)
  })

  it('submits a non-whitelist email domain so the backend can enforce its registration quota', async () => {
    getPublicSettingsMock.mockResolvedValueOnce({
      ...publicSettings,
      turnstile_enabled: false,
      registration_email_suffix_whitelist: ['allowed.com'],
      registration_email_domain_quota_enabled: true
    })

    const wrapper = mountRegister()
    await flushPromises()
    await wrapper.get('#email').setValue('first@custom.example')
    await wrapper.get('#password').setValue('secret-123')
    await wrapper.get('#confirmPassword').setValue('secret-123')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(registerMock).toHaveBeenCalledWith(
      expect.objectContaining({ email: 'first@custom.example' })
    )
    expect(showErrorMock).not.toHaveBeenCalled()
  })

  it('shows the localized registration domain quota message returned by the backend', async () => {
    getPublicSettingsMock.mockResolvedValueOnce({
      ...publicSettings,
      turnstile_enabled: false,
      registration_email_suffix_whitelist: ['allowed.com'],
      registration_email_domain_quota_enabled: true
    })
    registerMock.mockRejectedValueOnce({
      reason: 'EMAIL_DOMAIN_REGISTRATION_LIMIT',
      message: 'raw backend message'
    })

    const wrapper = mountRegister()
    await flushPromises()
    await wrapper.get('#email').setValue('second@custom.example')
    await wrapper.get('#password').setValue('secret-123')
    await wrapper.get('#confirmPassword').setValue('secret-123')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(showErrorMock).toHaveBeenCalledWith(
      '该邮箱域名无法注册新账户。请使用主流邮箱注册；如需使用企业邮箱，请联系客服添加域名白名单。'
    )
  })

  // 域名限量注册开关默认关闭：恢复 PR5423 之前的客户端白名单预检，非白名单域名不发起注册请求。
  it('rejects a non-whitelist email domain locally when the domain quota switch is disabled', async () => {
    getPublicSettingsMock.mockResolvedValueOnce({
      ...publicSettings,
      turnstile_enabled: false,
      registration_email_suffix_whitelist: ['allowed.com']
    })

    const wrapper = mountRegister()
    await flushPromises()
    await wrapper.get('#email').setValue('first@custom.example')
    await wrapper.get('#password').setValue('secret-123')
    await wrapper.get('#confirmPassword').setValue('secret-123')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(registerMock).not.toHaveBeenCalled()
    // 校验失败通过 validationToastMessage watcher 弹 toast
    expect(showErrorMock).toHaveBeenCalledWith('auth.emailSuffixNotAllowedWithAllowed')
    expect(wrapper.get('#email').classes()).toContain('input-error')
  })

  it('still submits whitelisted email domains when the domain quota switch is disabled', async () => {
    getPublicSettingsMock.mockResolvedValueOnce({
      ...publicSettings,
      turnstile_enabled: false,
      registration_email_suffix_whitelist: ['allowed.com']
    })

    const wrapper = mountRegister()
    await flushPromises()
    await wrapper.get('#email').setValue('user@allowed.com')
    await wrapper.get('#password').setValue('secret-123')
    await wrapper.get('#confirmPassword').setValue('secret-123')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(registerMock).toHaveBeenCalledWith(
      expect.objectContaining({ email: 'user@allowed.com' })
    )
    expect(showErrorMock).not.toHaveBeenCalled()
  })
})

import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { useAuthStore } from '@/stores/auth'

const post = vi.hoisted(() => vi.fn())
vi.mock('@/api/client', () => ({ apiClient: { post } }))
vi.mock('@/api', async () => ({ authAPI: await import('@/api/auth') }))

describe('邮箱注册凭据', () => {
  const request = { email: 'user@example.com', password: 'secret-123', username: '张三', group_ids: [12] }

  beforeEach(() => {
    setActivePinia(createPinia())
    localStorage.clear()
  })

  it('待审核响应不写入任何认证信息', async () => {
    post.mockResolvedValueOnce({ data: { pending_review: true } })
    const store = useAuthStore()
    await expect(store.register(request)).resolves.toBeNull()
    expect(post).toHaveBeenCalledWith('/auth/register', request)
    expect(store.isAuthenticated).toBe(false)
    expect(store.user).toBeNull()
    expect(localStorage.length).toBe(0)
  })

  it('自动启用账号保持原有登录和持久化行为', async () => {
    const user = { id: 1, email: request.email, username: request.username }
    post.mockResolvedValueOnce({ data: { access_token: 'test-token', user } })
    const store = useAuthStore()
    await expect(store.register(request)).resolves.toEqual(user)
    expect(store.isAuthenticated).toBe(true)
    expect(localStorage.getItem('auth_token')).toBe('test-token')
    expect(JSON.parse(localStorage.getItem('auth_user')!)).toEqual(user)
  })
})

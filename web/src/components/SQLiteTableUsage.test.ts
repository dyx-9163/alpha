// @vitest-environment happy-dom
import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { apiGet } from '../api/client'
import { getCurrentLocale, setLocale } from '../i18n'
import SQLiteTableUsage from './SQLiteTableUsage.vue'

vi.mock('../api/client', () => ({ apiGet: vi.fn() }))
const originalLocale = getCurrentLocale()
afterEach(() => {
  setLocale(originalLocale)
  vi.resetAllMocks()
})
const panel = () => mount(SQLiteTableUsage, {
  props: { active: true },
  global: { stubs: {
    ElButton: { template: '<button><slot/></button>' },
    ElAlert: { props: ['title'], template: '<aside>{{ title }}</aside>' }
  } }
})

describe('table usage', () => {
  it('only analyzes on demand, compares server snapshots and labels estimates', async () => {
    setLocale('zh')
    const wrapper = panel()
    const first = { at: '2026-07-10T12:15:00Z', tables: [
      { name: 'task_logs', rows: 20, bytes: 2048, estimated: true, eligibleBytes: 1024 },
      { name: 'users', rows: 1, bytes: 512, estimated: false }
    ] }
    vi.mocked(apiGet).mockResolvedValueOnce(first).mockResolvedValueOnce({
      ...first, at: '2026-07-11T00:15:00Z', previousAt: first.at, previousBytes: { task_logs: 1024, users: 512 }
    })
    expect(apiGet).not.toHaveBeenCalled()
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(apiGet).toHaveBeenCalledWith('/maintenance/space/tables')
    expect(wrapper.text()).toContain('首次分析')
    expect(wrapper.findAll('tbody tr')[0].text()).toContain('≈ 2.00 KiB')
    expect(wrapper.findAll('tbody tr')[0].text()).toContain('≈ 1.00 KiB')
    expect(wrapper.findAll('tbody tr')[1].text()).toContain('—')
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('+2.00 KiB')
    wrapper.unmount()
  })

  it('handles failure without scheduling retries', async () => {
    setLocale('en')
    vi.mocked(apiGet).mockRejectedValueOnce(new Error('busy'))
    const wrapper = panel()
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(wrapper.get('aside').text()).toBe('busy')
    expect(apiGet).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })
})

// @vitest-environment happy-dom
import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { apiGet, apiPost } from '../api/client'
import { getCurrentLocale, setLocale } from '../i18n'
import DataMaintenancePanel from './DataMaintenancePanel.vue'

vi.mock('../api/client', () => ({ apiGet: vi.fn(), apiPost: vi.fn(), apiDelete: vi.fn(), apiDownload: vi.fn() }))
vi.mock('element-plus', () => ({ ElMessage: { success: vi.fn(), warning: vi.fn(), error: vi.fn() } }))
const url = '/maintenance/database-backup/light'
const initial = getCurrentLocale()
function mountBackup(canManage = true, freeBytes = 900000000) {
  vi.mocked(apiGet).mockImplementation(async path => path === url
    ? { auditDays: 180, taskDays: 90, estimatedBytes: 120000, requiredBytes: 300000000, freeBytes }
    : { items: [] })
  return mount(DataMaintenancePanel, {
    props: { canManage, disabledReason: '' },
    global: { stubs: {
      DataTable: true, KeyValueGrid: true, ConfirmAction: true,
      ElButton: { template: '<button><slot/></button>' },
      ElTooltip: { template: '<div><slot/></div>' },
      ElAlert: { props: ['title'], template: '<p>{{ title }}</p>' }
    } }
  })
}
beforeEach(() => {
  vi.resetAllMocks()
  setLocale('zh')
})
afterEach(() => setLocale(initial))

it('requires a preview and explicit approval of the current retention days', async () => {
  const panel = mountBackup()
  expect(apiGet).not.toHaveBeenCalledWith(url)
  await panel.findAll('button')[1].trigger('click')
  await flushPromises()
  expect(panel.text()).toContain('180 天')
  expect(panel.text()).toContain('90 天')
  expect(apiPost).not.toHaveBeenCalled()
  vi.mocked(apiPost).mockResolvedValue({ taskId: 'job' })
  await panel.findAll('button')[2].trigger('click')
  await flushPromises()
  expect(apiPost).toHaveBeenCalledWith(url + '?confirm=true&auditDays=180&taskDays=90')
  expect(panel.text()).toContain('job')
  panel.unmount()
})

it('blocks submission on insufficient space or permission loss', async () => {
  const panel = mountBackup(true, 0)
  await panel.findAll('button')[1].trigger('click')
  await flushPromises()
  expect(panel.text()).toContain('空间不足')
  expect(panel.findAll('button')[2].attributes('disabled')).toBeDefined()
  await panel.setProps({ canManage: false })
  expect(panel.text()).not.toContain('180 天')
  expect(panel.findAll('button')[1].attributes('disabled')).toBeDefined()
  expect(apiPost).not.toHaveBeenCalled()
  panel.unmount()
})

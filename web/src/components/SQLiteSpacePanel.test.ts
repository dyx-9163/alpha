// @vitest-environment happy-dom
import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { apiGet, apiPost } from '../api/client'
import { confirmAction } from '../composables/useConfirmAction'
import { getCurrentLocale, setLocale } from '../i18n'
import SettingsView from '../views/SettingsView.vue'
import SQLiteSpacePanel from './SQLiteSpacePanel.vue'

vi.mock('../api/client', () => ({ apiGet: vi.fn(), apiPost: vi.fn() }))
vi.mock('../composables/useConfirmAction', () => ({ confirmAction: vi.fn() }))
vi.mock('../composables/usePermissions', () => ({ usePermissions: () => ({ can: () => true, deniedText: '' }) }))
vi.mock('element-plus', () => ({ ElMessage: { success: vi.fn() } }))

const originalLocale = getCurrentLocale()
const endpoint = '/maintenance/space'
const progress = endpoint + '/progress'
const GiB = 1024 ** 3
const report = {
  fileBytes: 70 * GiB, reusableBytes: 50 * GiB, estimatedBytes: 20 * GiB, walBytes: 1024,
  freeBytes: 110 * GiB, requiredBytes: 25 * GiB, backupBytes: GiB, backupFreeBytes: 150 * GiB,
  backupDir: '/var/backup', canArchive: true, recommended: true, checkedAt: '2026-07-10T12:15:00+08:00'
}
const idle = { report, history: [] }
const running = {
  id: 'check-1', status: 'running', stage: 'compact', startedAt: report.checkedAt,
  beforeBytes: report.fileBytes, afterBytes: 0, releasedBytes: 0, retained: false, archived: false
}
const complete = {
  ...running, status: 'success', stage: 'complete', finishedAt: '2026-07-10T12:23:00+08:00',
  afterBytes: 19 * GiB, retained: true
}
const maintenance = Object.assign(new Error('Unavailable'), { status: 503 })

function panel(canManage = true) {
  return mount(SQLiteSpacePanel, {
    props: { active: true, canManage },
    global: {
      stubs: {
        ElButton: { template: '<button><slot/></button>' },
        ElCheckbox: { name: 'ElCheckbox', props: ['modelValue'], template: '<label><slot/></label>' },
        ElAlert: { props: ['title', 'description'], template: '<div>{{ title }} {{ description }}</div>' },
        StatusTag: { props: ['label'], template: '<strong>{{ label }}</strong>' }
      }
    }
  })
}
function button(wrapper: ReturnType<typeof panel>, label: string) {
  return wrapper.findAll('button').find(b => b.text() === label)!
}

describe('SQLite space maintenance', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
    vi.resetAllMocks()
    vi.mocked(apiGet).mockResolvedValue(idle)
    vi.mocked(confirmAction).mockResolvedValue(undefined)
    setLocale('zh')
  })
  afterEach(() => {
    vi.useRealTimers()
    setLocale(originalLocale)
  })

  it('only reads capacity with settings.manage and clears it on permission loss', async () => {
    const wrapper = panel(false)
    expect(apiGet).not.toHaveBeenCalled()
    expect(wrapper.text()).toBe('')
    await wrapper.setProps({ canManage: true })
    await flushPromises()
    expect(apiGet).toHaveBeenCalledWith(endpoint)
    expect(wrapper.text()).toContain('70.00 GiB')
    expect(wrapper.text()).toContain('1.00 KiB')
    expect(wrapper.text()).toContain('2026-07-10 12:15:00+08:00')
    expect(wrapper.text()).toContain('达到预警阈值')
    expect(wrapper.text()).toContain('超过 5 GiB，且占比超过 30%')
    expect(wrapper.text()).toContain('同盘额外备份也会占用')
    expect(wrapper.find('input').exists()).toBe(false)
    await wrapper.setProps({ canManage: false })
    expect(wrapper.text()).toBe('')
    expect(apiPost).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('honors backend blockers and insufficient disk space on recheck, and never sends an unavailable archive option', async () => {
    vi.mocked(apiGet).mockResolvedValueOnce({ ...idle, report: { ...report, blocker: '请先结束日志清理' } })
    const wrapper = panel()
    await flushPromises()
    expect(wrapper.text()).toContain('请先结束日志清理')
    expect(button(wrapper, '回收空间').attributes('disabled')).toBeDefined()
    const checkbox = wrapper.getComponent({ name: 'ElCheckbox' })
    checkbox.vm.$emit('update:modelValue', true)
    vi.mocked(apiGet).mockResolvedValueOnce({ ...idle, report: { ...report, freeBytes: 5 * GiB } })
    await button(wrapper, '重新检测').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('可用空间不足')
    expect(button(wrapper, '回收空间').attributes('disabled')).toBeDefined()
    vi.mocked(apiGet).mockResolvedValueOnce({ ...idle, report: { ...report, canArchive: false, recommended: false } })
    await button(wrapper, '重新检测').trigger('click')
    await flushPromises()
    expect(checkbox.attributes('disabled')).toBeDefined()
    expect(checkbox.props('modelValue')).toBe(false)
    expect(wrapper.text()).toContain('暂时无需回收')
    vi.mocked(apiPost).mockRejectedValueOnce(new Error('检测条件已变化'))
    await button(wrapper, '回收空间').trigger('click')
    await flushPromises()
    expect(apiPost).toHaveBeenCalledWith(endpoint + '/run', { confirm: true, archive: false })
    expect(wrapper.text()).toContain('检测条件已变化')
    wrapper.unmount()
  })

  it('confirms disruption, polls only progress, then refreshes history with the retained original', async () => {
    const wrapper = panel()
    await flushPromises()
    wrapper.getComponent({ name: 'ElCheckbox' }).vm.$emit('update:modelValue', true)
    vi.mocked(confirmAction).mockRejectedValueOnce('cancel')
    await button(wrapper, '回收空间').trigger('click')
    await flushPromises()
    expect(vi.mocked(confirmAction).mock.calls[0][0].message).toMatch(/暂停普通操作.*容器不会停止.*25.00 GiB.*验收新库.*\/var\/backup/)
    expect(apiPost).not.toHaveBeenCalled()
    vi.mocked(apiPost).mockResolvedValueOnce({ taskId: running.id, status: 'running' })
    vi.mocked(apiGet)
      .mockResolvedValueOnce({ operation: running })
      .mockResolvedValueOnce({ operation: { ...running, stage: 'verify' } })
      .mockResolvedValueOnce({ operation: complete })
      .mockResolvedValueOnce({ ...idle, operation: complete, history: [complete] })
    await button(wrapper, '回收空间').trigger('click')
    await flushPromises()
    expect(apiPost).toHaveBeenCalledWith(endpoint + '/run', { confirm: true, archive: true })
    expect(wrapper.emitted('maintenance')).toEqual([[true]])
    expect(wrapper.text()).toContain('重建紧凑数据库')
    expect(wrapper.text()).toContain('无需退出登录')
    expect(wrapper.text()).not.toContain('释放旧库')
    await vi.advanceTimersByTimeAsync(2000)
    expect(wrapper.text()).toContain('校验新库')
    await vi.advanceTimersByTimeAsync(2000)
    await flushPromises()
    expect(wrapper.emitted('maintenance')).toEqual([[true], [false]])
    expect(wrapper.text()).toContain('缩小 51.00 GiB')
    expect(wrapper.findAll('tbody tr')).toHaveLength(1)
    expect(wrapper.text()).toContain('释放旧库')
    await vi.advanceTimersByTimeAsync(30000)
    expect(vi.mocked(apiGet).mock.calls).toEqual([[endpoint], [progress], [progress], [progress], [endpoint]])
    wrapper.unmount()
  })

  it.each([true, false])('requires explicit acceptance before release, archived=%s', async archived => {
    const item = { ...complete, archived }
    vi.mocked(apiGet).mockResolvedValueOnce({ ...idle, history: [item] })
    const wrapper = panel()
    await flushPromises()
    vi.mocked(confirmAction).mockRejectedValueOnce('cancel')
    await button(wrapper, '释放旧库').trigger('click')
    await flushPromises()
    const message = vi.mocked(confirmAction).mock.calls[0][0].message
    expect(message).toMatch(/已验收新库.*check-1.*不可撤销/)
    expect(message).toContain(archived ? '不会删除备份目录中的副本' : '未额外备份原库')
    expect(apiPost).not.toHaveBeenCalled()
    vi.mocked(apiPost).mockResolvedValueOnce({ ...idle, history: [{ ...item, retained: false, releasedBytes: 47 * GiB }] })
    await button(wrapper, '释放旧库').trigger('click')
    await flushPromises()
    expect(apiPost).toHaveBeenCalledWith(endpoint + '/release', { confirm: true, id: 'check-1' })
    expect(wrapper.find('tbody').text()).toContain('47.00 GiB')
    expect(wrapper.find('tbody').text()).toContain('已释放')
    expect(wrapper.find('tbody button').exists()).toBe(false)
    wrapper.unmount()
  })

  it('recovers the progress view on 503, stops polling when hidden, and locks actions for manual recovery', async () => {
    setLocale('en')
    vi.mocked(apiGet)
      .mockRejectedValueOnce(maintenance)
      .mockResolvedValueOnce({ operation: running })
      .mockResolvedValueOnce({ operation: { ...running, status: 'recovery_required', error: 'Verify the original file' } })
    const wrapper = panel()
    await flushPromises()
    expect(wrapper.text()).toContain('Building a compact database')
    expect(wrapper.text()).not.toContain('Unavailable')
    await wrapper.setProps({ active: false })
    await vi.advanceTimersByTimeAsync(10000)
    expect(apiGet).toHaveBeenCalledTimes(2)
    await wrapper.setProps({ active: true })
    await flushPromises()
    expect(vi.mocked(apiGet).mock.calls).toEqual([[endpoint], [progress], [progress]])
    expect(wrapper.text()).toContain('Manual database recovery is required')
    expect(wrapper.text()).toContain('Verify the original file')
    expect(wrapper.findAll('button').map(b => b.text())).toEqual(['Refresh'])
    expect(wrapper.emitted('maintenance')).toEqual([[true]])
    wrapper.unmount()
  })

  it('shows failures and rollbacks without offering to remove recovery files', async () => {
    vi.mocked(apiGet).mockResolvedValueOnce({ ...idle, history: [
      { ...complete, status: 'rolled_back', error: '已恢复原文件' },
      { ...complete, id: 'check-2', status: 'failed', error: '新库校验失败' }
    ] })
    const wrapper = panel()
    await flushPromises()
    expect(wrapper.text()).toContain('已回滚')
    expect(wrapper.text()).toContain('新库校验失败')
    expect(wrapper.find('tbody button').exists()).toBe(false)
    wrapper.unmount()
  })

  it('switches Settings to progress on 503 and suspends the retention poll until maintenance ends', async () => {
    const retention = '/maintenance/retention'
    let servicing = true
    vi.mocked(apiGet).mockImplementation(async path => {
      if (path === progress) return { operation: servicing ? running : complete }
      if (servicing) throw maintenance
      if (path === retention) return {
        policy: { enabled: false, time: '02:30', auditDays: 30, taskDays: 7, batchSize: 200, intervalMs: 50, maxMinutes: 45 },
        state: { status: 'idle' }
      }
      return { ...idle, operation: complete }
    })
    const container = { template: '<div><slot/></div>' }
    const wrapper = mount(SettingsView, {
      attachTo: document.body,
      global: {
        directives: { loading: () => {} },
        stubs: {
          ElTabs: container, ElTabPane: container, ElRadioGroup: true, ElRadioButton: true,
          ElButton: container, ElTooltip: true, ElTable: true, ElTableColumn: true, RouterLink: true,
          ElInputNumber: true, ElForm: true, ElFormItem: true, ElInput: true, ElCheckbox: true, ElSwitch: true,
          ElAlert: { props: ['title'], template: '<div>{{ title }}</div>' },
          KeyValueGrid: true, StatusTag: true, DataMaintenancePanel: true, UserManagementPanel: true, ControlPlaneHealthPanel: true
        }
      }
    })
    await flushPromises()
    expect(wrapper.text()).toContain('重建紧凑数据库')
    expect(wrapper.get('.log-maintenance').isVisible()).toBe(false)
    vi.mocked(apiGet).mockClear()
    await vi.advanceTimersByTimeAsync(32000)
    expect(vi.mocked(apiGet).mock.calls.every(([path]) => path === progress)).toBe(true)
    servicing = false
    await vi.advanceTimersByTimeAsync(2000)
    await flushPromises()
    expect(apiGet).toHaveBeenCalledWith(retention)
    expect(wrapper.get('.log-maintenance').isVisible()).toBe(true)
    expect(wrapper.text()).toContain('数据保留')
    expect(wrapper.text()).not.toContain('Unavailable')
    wrapper.unmount()
  })
})

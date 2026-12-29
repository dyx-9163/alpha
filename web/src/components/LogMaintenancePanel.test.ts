// @vitest-environment happy-dom
import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { apiGet, apiPost, apiPut } from '../api/client'
import { confirmAction } from '../composables/useConfirmAction'
import { getCurrentLocale, setLocale } from '../i18n'
import LogMaintenancePanel from './LogMaintenancePanel.vue'

vi.mock('../api/client', () => ({ apiGet: vi.fn(), apiPost: vi.fn(), apiPut: vi.fn() }))
vi.mock('../composables/useConfirmAction', () => ({ confirmAction: vi.fn() }))
vi.mock('element-plus', () => ({ ElMessage: { success: vi.fn() } }))

const originalLocale = getCurrentLocale()
const policy = { enabled: false, time: '02:30', auditDays: 30, taskDays: 7, batchSize: 200, intervalMs: 50, maxMinutes: 45 }
const idle = { policy, serverTime: '2026-07-10T12:15:00+08:00', state: { status: 'idle', scanned: 0, deleted: {} } }
const running = {
  ...idle, state: {
    status: 'running', taskId: 'job-1', trigger: 'manual', table: 'task_logs', scanned: 500,
    auditCutoff: '2026-06-10T02:30:00+08:00', taskCutoff: '2026-07-03T02:30:00+08:00',
    deleted: { task_logs: 20, audit_logs: 5 }
  }
}

function panel(canManage = true) {
  return mount(LogMaintenancePanel, {
    props: { active: true, canManage, disabledReason: 'No permission' },
    global: {
      directives: { loading: () => {} },
      stubs: {
        ElButton: { template: '<button><slot/></button>' },
        ElAlert: { props: ['title'], template: '<div>{{ title }}</div>' },
        ElForm: { template: '<form><slot/></form>' },
        ElFormItem: { template: '<div><slot/></div>' },
        ElInputNumber: { name: 'ElInputNumber', props: ['modelValue'], template: '<output>{{ modelValue }}</output>' },
        ElInput: { name: 'ElInput', template: '<input/>' },
        ElSwitch: { name: 'ElSwitch', template: '<div/>' },
        ElSelect: { name: 'ElSelect', props: ['modelValue'], template: '<div><slot/></div>' },
        ElOption: { props: ['label'], template: '<span>{{ label }}</span>' },
        StatusTag: { props: ['label'], template: '<strong>{{ label }}</strong>' },
        RouterLink: { template: '<a><slot/></a>' }
      }
    }
  })
}

describe('log maintenance', () => {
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

  it('does not request maintenance data or render actions without settings.manage', async () => {
    const wrapper = panel(false)
    await flushPromises()
    expect(wrapper.text()).toContain('No permission')
    expect(wrapper.find('button').exists()).toBe(false)
    expect(apiGet).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('opts existing schedules into metadata cleanup explicitly', async () => {
    vi.mocked(apiPut).mockResolvedValueOnce({ ...idle, policy: { ...policy, extended: true } })
    const wrapper = panel()
    await flushPromises()
    wrapper.findAllComponents({ name: 'ElSwitch' })[1].vm.$emit('update:modelValue', true)
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text() === '保存')!.trigger('click')
    await flushPromises()
    expect(apiPut).toHaveBeenCalledWith('/maintenance/retention', { ...policy, extended: true })
    expect(wrapper.text()).toContain('不删除文件')
    wrapper.unmount()
  })

  it('confirms both manual cleanup scopes and keeps a cancelled run out of the task queue', async () => {
    vi.mocked(confirmAction).mockRejectedValueOnce('cancel')
    const wrapper = panel()
    await flushPromises()
    const run = wrapper.findAll('button').find(b => b.text() === '立即清理')!
    await run.trigger('click')
    await flushPromises()
    expect(vi.mocked(confirmAction).mock.calls[0][0].message).toMatch(/30 天.*7 天.*不可撤销.*SQLite/)
    expect(apiPost).not.toHaveBeenCalled()
    vi.mocked(apiPost).mockResolvedValueOnce({ taskId: 'job-1', status: 'pending' })
    vi.mocked(apiGet).mockResolvedValue(running)
    await run.trigger('click')
    await flushPromises()
    expect(apiPost).toHaveBeenCalledWith('/maintenance/retention/run')
    expect(wrapper.text()).toContain('job-1')
    expect(wrapper.text()).toContain('已删除 25 行')
    expect(wrapper.text()).toContain('任务日志20')
    wrapper.unmount()
  })

  it('keeps legacy pacing until a mode is selected and validates the new interval', async () => {
    const wrapper = panel()
    await flushPromises()
    const select = wrapper.getComponent({ name: 'ElSelect' })
    expect(select.props('modelValue')).toBe('conservative')
    select.vm.$emit('change', 'fast')
    await flushPromises()
    const fields = wrapper.findAllComponents({ name: 'ElInputNumber' })
    expect(fields[2].props('modelValue')).toBe(500)
    expect(fields[3].props('modelValue')).toBe(1)
    fields[3].vm.$emit('update:modelValue', 0)
    await flushPromises()
    const save = () => wrapper.findAll('button').find(b => b.text() === '保存')!
    expect(save().attributes('disabled')).toBeUndefined()
    select.vm.$emit('change', 'smart')
    await flushPromises()
    expect(fields[3].props('modelValue')).toBe(5)
    fields[3].vm.$emit('update:modelValue', 0)
    await flushPromises()
    expect(save().attributes('disabled')).toBeDefined()
    fields[3].vm.$emit('update:modelValue', 5)
    await flushPromises()
    await save().trigger('click')
    expect(apiPut).toHaveBeenCalledWith('/maintenance/retention', { ...policy, mode: 'smart', intervalMs: 5, batchSize: 500 })
    wrapper.unmount()
  })

  it('reports the active mode, yield state and live estimates independently of the next policy', async () => {
    vi.mocked(apiGet).mockResolvedValueOnce({
      ...running, state: { ...running.state, runPolicy: { ...policy, mode: 'smart' } },
      live: { reason: 'job', limit: 125, rowsPerSecond: 121, etaSeconds: 118, sleepMs: 250, queueMs: 2, transactionMs: 12 }
    })
    const wrapper = panel()
    await flushPromises()
    expect(wrapper.text()).toContain('本轮模式智能')
    expect(wrapper.text()).toContain('等待其他任务完成')
    expect(wrapper.text()).toContain('121 条/秒')
    expect(wrapper.text()).toContain('约 2 分钟')
    expect(wrapper.text()).toContain('事务耗时 12 毫秒')
    wrapper.unmount()
  })

  it('rejects empty scope and incorrect times and saves the full policy with one category skipped', async () => {
    const wrapper = panel()
    await flushPromises()
    const [audit, task] = wrapper.findAllComponents({ name: 'ElInputNumber' })
    audit.vm.$emit('update:modelValue', 0)
    task.vm.$emit('update:modelValue', 0)
    await flushPromises()
    expect(wrapper.text()).toContain('不能同时为 0')
    task.vm.$emit('update:modelValue', 90)
    const time = wrapper.getComponent({ name: 'ElInput' })
    time.vm.$emit('update:modelValue', '27:30')
    await flushPromises()
    expect(wrapper.text()).toContain('HH:mm')
    time.vm.$emit('update:modelValue', '03:30')
    wrapper.getComponent({ name: 'ElSwitch' }).vm.$emit('update:modelValue', true)
    await flushPromises()
    expect(wrapper.findAll('button').find(b => b.text() === '立即清理')!.attributes('disabled')).toBeDefined()
    const updated = { ...policy, auditDays: 0, taskDays: 90, time: '03:30', enabled: true }
    vi.mocked(apiPut).mockResolvedValueOnce({ ...idle, policy: updated, nextRunAt: '2026-07-11T03:30:00+08:00' })
    await wrapper.findAll('button').find(b => b.text() === '保存')!.trigger('click')
    await flushPromises()
    expect(vi.mocked(confirmAction).mock.calls[0][0].message).toMatch(/03:30.*跳过.*90 天/)
    expect(vi.mocked(confirmAction).mock.calls[0][0].message).not.toContain('新策略从下一轮生效')
    expect(apiPut).toHaveBeenCalledWith('/maintenance/retention', updated)
    expect(wrapper.text()).toContain('2026-07-11 03:30:00+08:00')
    wrapper.unmount()
  })

  it('refreshes progress without overwriting an edit, pauses, and resumes with the original cutoffs', async () => {
    vi.mocked(apiGet).mockResolvedValue(running)
    const wrapper = panel()
    await flushPromises()
    const audit = wrapper.findAllComponents({ name: 'ElInputNumber' })[0]
    audit.vm.$emit('update:modelValue', 120)
    vi.mocked(apiGet).mockResolvedValueOnce({ ...running, state: { ...running.state, scanned: 600 } })
    await vi.advanceTimersByTimeAsync(3000)
    await flushPromises()
    expect(audit.text()).toBe('120')
    expect(wrapper.text()).toContain('600')
    expect(wrapper.text()).toContain('下一轮生效')
    vi.mocked(apiPost).mockResolvedValueOnce({ ...running, state: { ...running.state, status: 'paused', reason: 'manual' } })
    await wrapper.findAll('button').find(b => b.text() === '暂停')!.trigger('click')
    await flushPromises()
    expect(apiPost).toHaveBeenCalledWith('/maintenance/retention/pause')
    expect(wrapper.text()).toContain('已手动暂停')
    expect(audit.text()).toBe('120')
    vi.mocked(apiPost).mockResolvedValueOnce({ taskId: 'job-2', status: 'pending' })
    await wrapper.findAll('button').find(b => b.text() === '继续清理')!.trigger('click')
    await flushPromises()
    expect(vi.mocked(confirmAction).mock.calls[0][0].message).toMatch(/2026-06-10.*2026-07-03.*不可撤销/)
    expect(apiPost).toHaveBeenCalledWith('/maintenance/retention/resume')
    await wrapper.setProps({ active: false })
    vi.mocked(apiGet).mockClear()
    await vi.advanceTimersByTimeAsync(30001)
    expect(apiGet).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('confirms ending a failed run and reports backend errors without losing progress', async () => {
    setLocale('en')
    vi.mocked(apiGet).mockResolvedValue({ ...running, state: { ...running.state, status: 'failed', reason: 'error' } })
    vi.mocked(apiPost).mockRejectedValueOnce(new Error('Could not end cleanup'))
    const wrapper = panel()
    await flushPromises()
    expect(wrapper.text()).toContain('Check the task log')
    await wrapper.findAll('button').find(b => b.text() === 'End this run')!.trigger('click')
    await flushPromises()
    expect(vi.mocked(confirmAction).mock.calls[0][0].message).toContain('will not be restored')
    expect(apiPost).toHaveBeenCalledWith('/maintenance/retention/discard')
    expect(wrapper.text()).toContain('Could not end cleanup')
    expect(wrapper.text()).toContain('Rows deleted · 25')
    wrapper.unmount()
  })

  it.each([
    ['busy', '数据库响应持续缓慢'],
    ['policy', '本轮不会自动继续。手动继续仍沿用原截止时间'],
    ['lowDisk', '256 MiB']
  ])('explains why %s requires manual resumption and never automatically posts a resume', async (reason, explanation) => {
    vi.mocked(apiGet).mockResolvedValue({
      ...running, policy: { ...policy, enabled: true }, state: { ...running.state, status: 'paused', reason }
    })
    const wrapper = panel()
    await flushPromises()
    expect(wrapper.text()).toContain(explanation)
    expect(wrapper.text()).toContain('手动继续')
    expect(wrapper.text()).not.toContain('立即清理')
    await vi.advanceTimersByTimeAsync(30001)
    expect(apiPost).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('lets a pending task pause and hides conflicting actions until it is paused', async () => {
    vi.mocked(apiGet).mockResolvedValue({ ...running, state: { ...running.state, status: 'pending' } })
    vi.mocked(apiPost).mockResolvedValueOnce({ ...running, state: { ...running.state, status: 'pausing' } })
    const wrapper = panel()
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text() === '暂停')!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('正在暂停')
    expect(wrapper.findAll('button').map(b => b.text())).toEqual(['保存'])
    wrapper.unmount()
  })

  it.each(['pending', 'running', 'pausing', 'paused', 'failed'])('confirms when a new schedule takes effect while %s', async status => {
    vi.mocked(apiGet).mockResolvedValue({ ...running, state: { ...running.state, status } })
    vi.mocked(confirmAction).mockRejectedValueOnce('cancel')
    const wrapper = panel()
    await flushPromises()
    wrapper.getComponent({ name: 'ElSwitch' }).vm.$emit('update:modelValue', true)
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text() === '保存')!.trigger('click')
    await flushPromises()
    expect(vi.mocked(confirmAction).mock.calls[0][0].message).toContain('新策略从下一轮生效。本轮继续时沿用原截止时间。')
    expect(apiPut).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('uses the original cutoffs while saving a new policy for the next run', async () => {
    vi.mocked(apiGet).mockResolvedValue(running)
    const wrapper = panel()
    await flushPromises()
    wrapper.findAllComponents({ name: 'ElInputNumber' })[0].vm.$emit('update:modelValue', 60)
    await flushPromises()
    vi.mocked(apiPut).mockResolvedValueOnce({ ...running, policy: { ...policy, auditDays: 60 } })
    await wrapper.findAll('button').find(b => b.text() === '保存')!.trigger('click')
    await flushPromises()
    expect(apiPut).toHaveBeenCalledWith('/maintenance/retention', { ...policy, auditDays: 60 })
    expect(apiPost).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('2026-06-10 02:30:00+08:00')
    expect(wrapper.text()).toContain('2026-07-03 02:30:00+08:00')
    wrapper.unmount()
  })

  it('shows when a scheduled window can resume and requires confirmation to discard its progress', async () => {
    vi.mocked(apiGet).mockResolvedValue({
      ...running, policy: { ...policy, enabled: true }, nextRunAt: '2026-07-11T02:30:00+08:00',
      state: { ...running.state, status: 'paused', trigger: 'scheduled', reason: 'window' }
    })
    const wrapper = panel()
    await flushPromises()
    expect(wrapper.text()).toContain('已达到本轮执行窗口上限')
    expect(wrapper.text()).toContain('2026-07-11 02:30:00+08:00')
    const discard = wrapper.findAll('button').find(b => b.text() === '结束本轮')!
    vi.mocked(confirmAction).mockRejectedValueOnce('cancel')
    await discard.trigger('click')
    await flushPromises()
    expect(apiPost).not.toHaveBeenCalled()
    vi.mocked(apiPost).mockResolvedValueOnce(idle)
    await discard.trigger('click')
    await flushPromises()
    expect(apiPost).toHaveBeenCalledWith('/maintenance/retention/discard')
    expect(wrapper.text()).toContain('立即清理')
    expect(wrapper.text()).not.toContain('job-1')
    wrapper.unmount()
  })
})

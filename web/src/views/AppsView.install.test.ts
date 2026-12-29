// @vitest-environment happy-dom

import { createPinia } from 'pinia'
import { flushPromises, shallowMount } from '@vue/test-utils'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { ElMessage } from 'element-plus'
import { apiGet, apiPost } from '../api/client'
import AppInstallDialog from '../components/AppInstallDialog.vue'
import AppsView from './AppsView.vue'

vi.mock('../api/client', async importOriginal => ({
  ...await importOriginal<typeof import('../api/client')>(),
  apiGet: vi.fn(),
  apiPost: vi.fn()
}))
vi.mock('../i18n', async importOriginal => ({
  ...await importOriginal<typeof import('../i18n')>(),
  useI18n: () => ({ t: (key: string) => key })
}))
vi.mock('../composables/usePermissions', () => ({ usePermissions: () => ({ can: () => true }) }))
vi.mock('element-plus', () => ({ ElMessage: { error: vi.fn(), warning: vi.fn() } }))

async function store(ready: boolean) {
  const modules = vi.fn().mockResolvedValue([{ name: 'gateway', displayName: 'Gateway', required: true }])
  vi.mocked(apiGet).mockImplementation(async path => {
    if (path.startsWith('/apps/catalog?')) return {
      aifar: { backendReady: true, deployable: ready, versions: ready ? ['runtime-v2'] : [] },
      mysql: { backendReady: true, deployable: true, versions: ['8.4.13'] }
    }
    if (path.startsWith('/apps/aifar/install-modules?')) return modules(path)
    if (path === '/apps/instances') return [{ app: 'docker', status: 'running', serverId: 's1' }]
    if (path === '/servers') return [{ id: 's1', name: 'test', host: 'localhost' }]
    if (path === '/tasks/scan') return { task: { id: 'scan', status: 'success' } }
    return []
  })
  vi.mocked(apiPost).mockImplementation(async () => {
    ready = !ready
    return { taskId: 'scan' }
  })
  const wrapper = shallowMount(AppsView, {
    global: {
      plugins: [createPinia()],
      stubs: {
        PageShell: { template: '<div><slot name="actions"/><slot/></div>' },
        ElTooltip: { template: '<span><slot/></span>' },
        ElButton: { template: '<button><slot/></button>' },
        ElTabs: true, ElTabPane: true, ElRadioGroup: true, ElRadioButton: true,
        ElTable: true, ElTableColumn: true, ElDialog: true, ElAlert: true, ElCheckbox: true,
        ElForm: true, ElFormItem: true, ElInput: true, ElTag: true
      }
    }
  })
  await flushPromises()
  const install = () => wrapper.findAll('.app-card button')
  return { wrapper, modules, install }
}

afterEach(() => {
  vi.clearAllMocks()
  localStorage.clear()
})

describe('app store optional install modules', () => {
  it('keeps missing resources disabled without requesting a bundle or blocking MySQL', async () => {
    const { wrapper, modules, install } = await store(false)
    expect(install()[0].attributes('disabled')).toBeDefined()
    await install()[1].trigger('click')
    expect(wrapper.getComponent(AppInstallDialog).props('app')?.name).toBe('mysql')
    expect(modules).not.toHaveBeenCalled()
    expect(ElMessage.error).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('enables a newly scanned bundle and loads its service list only on install', async () => {
    const { wrapper, modules, install } = await store(false)
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(install()[0].attributes('disabled')).toBeUndefined()
    expect(modules).not.toHaveBeenCalled()
    await install()[0].trigger('click')
    await flushPromises()
    expect(modules).toHaveBeenCalledWith(expect.stringContaining('/apps/aifar/install-modules?version=runtime-v2&lang='))
    const dialog = wrapper.getComponent(AppInstallDialog)
    expect(dialog.props('fields')?.find(field => field.name === 'selectedServices')?.defaultValue).toEqual(['gateway'])
    wrapper.unmount()
  })

  it('reports an actual module read failure and allows a retry', async () => {
    const { wrapper, modules, install } = await store(true)
    modules.mockRejectedValueOnce(new Error('invalid manifest'))
    await install()[0].trigger('click')
    await flushPromises()
    expect(ElMessage.error).toHaveBeenCalledWith('apps.installModulesLoadFailed')
    expect(wrapper.findComponent(AppInstallDialog).exists()).toBe(false)
    await install()[0].trigger('click')
    await flushPromises()
    expect(wrapper.getComponent(AppInstallDialog).props('modelValue')).toBe(true)
    wrapper.unmount()
  })
})

// @vitest-environment happy-dom

import { flushPromises, shallowMount } from '@vue/test-utils'
import { afterEach, expect, it, vi } from 'vitest'
import { apiPost } from '../../api/client'
import { getCurrentLocale, setLocale } from '../../i18n'
import ServerReplacementDialog from './ServerReplacementDialog.vue'

vi.mock('../../api/client', () => ({ apiPost: vi.fn() }))
vi.mock('element-plus', () => ({ ElMessage: { success: vi.fn(), error: vi.fn() } }))
vi.mock('vue-router', () => ({ useRouter: () => ({ push: vi.fn() }) }))

const originalLocale = getCurrentLocale()

afterEach(() => {
  setLocale(originalLocale)
  vi.clearAllMocks()
})

it.each(['zh', 'en'])('explains automatic Router handling and needs only the target and confirmation (%s)', async locale => {
  setLocale(locale)
  vi.mocked(apiPost).mockResolvedValue({ taskId: 'replace-3' })
  const source = { id: 's3', name: 'third', host: '10.0.0.3', port: 22, username: 'root', authType: 'password' }
  const target = { ...source, id: 's4', name: 'fourth', host: '10.0.0.4' }
  const wrapper = shallowMount(ServerReplacementDialog, {
    props: { modelValue: true, source, servers: [source, target] },
    global: {
      stubs: {
        ElDialog: { template: '<div><slot/><slot name="footer"/></div>' },
        ElAlert: { props: ['title'], template: '<aside>{{ title }}</aside>' },
        ElForm: { template: '<form><slot/></form>' },
        ElFormItem: { template: '<div><slot/></div>' },
        ElSelect: { template: '<select @change="$emit(\'update:modelValue\', $event.target.value)"><slot/></select>' },
        ElOption: { props: ['value'], template: '<option :value="value"/>' },
        ElCheckbox: { template: '<label><input type="checkbox" @change="$emit(\'update:modelValue\', $event.target.checked)"/><slot/></label>' },
        ElButton: { template: '<button><slot/></button>' }
      }
    }
  })

  const scope = wrapper.get('aside').text()
  expect(scope).toContain('MySQL Router')
  expect(scope).toContain(locale === 'zh' ? '未安装则跳过' : 'skips it if absent')
  expect(wrapper.get('label').text()).toContain('MySQL Router')
  await wrapper.get('select').setValue('s4')
  const submit = wrapper.get('button[type="primary"]')
  expect(submit.attributes('disabled')).toBeDefined()
  await wrapper.get('input').setValue(true)
  expect(submit.attributes('disabled')).toBeUndefined()
  await submit.trigger('click')
  await flushPromises()
  expect(apiPost).toHaveBeenCalledWith('/servers/s3/replace', { targetServerId: 's4', consumersReady: true })
  wrapper.unmount()
})

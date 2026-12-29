<template>
  <section v-if="canManage" class="space-panel">
    <header>
      <h2>{{ t('space.title') }}</h2>
      <el-button :loading="loading" :disabled="!!action" @click="refresh">
        {{ maintenance ? t('common.refresh') : t('space.check') }}
      </el-button>
    </header>
    <el-alert v-if="error" :title="error" type="error" :closable="false" show-icon />
    <div v-if="maintenance" aria-live="polite">
      <el-alert :title="t(recovery ? 'space.recovery' : 'space.inProgress')" :type="recovery ? 'error' : 'warning'" :closable="false" show-icon />
      <p v-if="operation"><strong>{{ t('space.stage.' + operation.stage) }}</strong> · {{ operation.id }} · {{ timestamp(operation.startedAt) }}</p>
      <p v-if="operation?.error" class="danger">{{ operation.error }}</p>
    </div>
    <template v-else-if="report">
      <p>{{ t('space.checked', { time: timestamp(report.checkedAt) }) }}</p>
      <dl>
        <div v-for="name in metrics" :key="name">
          <dt>{{ t('space.' + name) }}</dt>
          <dd>{{ bytes(report[name]) }}</dd>
        </div>
      </dl>
      <el-alert v-if="blocker" type="error" :title="blocker" :closable="false" show-icon />
      <el-alert v-if="report.recommended" type="warning" :title="t('space.recommended')" :closable="false" show-icon />
      <p v-else-if="!blocker">{{ t('space.notRecommended') }}</p>
      <el-alert :title="t('space.risk')" :description="t('space.retainedNote')" type="warning" :closable="false" show-icon />
      <p>{{ t('space.backupDir') }} <code>{{ report.backupDir || '—' }}</code></p>
      <div class="actions">
        <el-checkbox v-model="archive" :disabled="!report.canArchive || unavailable">{{ t('space.archive') }}</el-checkbox>
        <el-button type="danger" plain :loading="action === 'run'" :disabled="unavailable || !!blocker" @click="confirmChange()">
          {{ t('space.run') }}
        </el-button>
      </div>
      <p v-if="!report.canArchive">{{ t('space.noArchive') }}</p>
      <h3>{{ t('space.history') }}</h3>
      <p v-if="!history.length">{{ t('space.empty') }}</p>
      <template v-else>
        <p>{{ t('space.actualNote') }}</p>
        <div class="history">
          <table>
            <thead>
              <tr>
                <th>{{ t('space.period') }}</th>
                <th>{{ t('common.status') }}</th>
                <th>{{ t('space.size') }}</th>
                <th>{{ t('space.released') }}</th>
                <th>{{ t('space.oldDatabase') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="item in history" :key="item.id">
                <td>{{ timestamp(item.startedAt) }}<br>{{ timestamp(item.finishedAt) }}<br><small>{{ item.id }}</small></td>
                <td>
                  <StatusTag :status="item.status" :label="t('space.status.' + item.status)" />
                  <p v-if="item.error" class="danger">{{ item.error }}</p>
                </td>
                <td>
                  {{ bytes(item.beforeBytes) }} → {{ item.status === 'success' ? bytes(item.afterBytes) : '—' }}
                  <p v-if="item.status === 'success'">{{ t('space.reduced', { size: bytes(Math.max(0, item.beforeBytes - item.afterBytes)) }) }}</p>
                </td>
                <td>{{ item.status === 'success' && !item.retained ? bytes(item.releasedBytes) : '—' }}</td>
                <td>
                  <template v-if="item.status === 'success'">
                    <strong>{{ t(item.retained ? 'space.kept' : 'space.removed') }}</strong>
                    <p :class="{ danger: item.retained && !item.archived }">{{ t(item.archived ? 'space.archived' : 'space.unarchived') }}</p>
                    <el-button v-if="item.retained" type="danger" plain size="small" :loading="action === item.id" :disabled="unavailable" @click="confirmChange(item)">
                      {{ t('space.release') }}
                    </el-button>
                  </template>
                  <template v-else>—</template>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { apiGet, apiPost, type ApiError } from '../api/client'
import { confirmAction } from '../composables/useConfirmAction'
import { useI18n } from '../i18n'
import StatusTag from './StatusTag.vue'

const metrics = ['fileBytes', 'reusableBytes', 'estimatedBytes', 'walBytes', 'freeBytes', 'requiredBytes', 'backupBytes', 'backupFreeBytes'] as const
type Report = Record<typeof metrics[number], number> & {
  backupDir: string
  canArchive: boolean
  recommended: boolean
  checkedAt: string
  blocker?: string
}
type Operation = {
  id: string
  status: 'running' | 'success' | 'failed' | 'rolled_back' | 'recovery_required'
  stage: 'drain' | 'checkpoint' | 'compact' | 'verify' | 'backup' | 'switch' | 'validate' | 'complete'
  startedAt: string
  finishedAt?: string
  beforeBytes: number
  afterBytes: number
  releasedBytes: number
  retained: boolean
  archived: boolean
  error?: string
}
type Snapshot = { report: Report, operation?: Operation, history: Operation[] }

const props = defineProps<{ active: boolean, canManage: boolean }>()
const emit = defineEmits<{ maintenance: [value: boolean] }>()
const { t } = useI18n()
const endpoint = '/maintenance/space'
const report = ref<Report>()
const history = ref<Operation[]>([])
const operation = ref<Operation>()
const maintenance = ref(false)
const recovery = computed(() => operation.value?.status === 'recovery_required')
const archive = ref(false)
const error = ref('')
const loading = ref(false)
const action = ref('')
const active = computed(() => props.active && props.canManage)
const unavailable = computed(() => !active.value || maintenance.value || !!action.value || loading.value || !!error.value)
const blocker = computed(() => {
  const data = report.value
  return data?.blocker || (data && data.freeBytes < data.requiredBytes ? t('space.lowDisk') : '')
})
let timer: ReturnType<typeof setTimeout> | undefined
let generation = 0

function bytes(value: number) {
  if (!Number.isFinite(value) || value < 0) return '—'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }
  return value.toFixed(unit ? 2 : 0) + ' ' + units[unit]
}
function timestamp(value?: string) {
  return value ? value.replace('T', ' ').replace(/\.\d+/, '') : '—'
}
function accept(data: Snapshot) {
  report.value = data.report
  if (!data.report.canArchive) archive.value = false
  operation.value = data.operation
  maintenance.value = data.operation?.status === 'running' || recovery.value
  const past = data.history || []
  history.value = data.operation?.id
    ? [data.operation, ...past.filter(entry => entry.id !== data.operation?.id)]
    : past
}
function stopPolling() {
  clearTimeout(timer)
  generation++
  loading.value = false
  action.value = ''
}
async function refresh() {
  if (!active.value || loading.value || action.value) return
  clearTimeout(timer)
  const request = generation
  loading.value = true
  error.value = ''
  try {
    if (!maintenance.value) {
      try {
        const data = await apiGet<Snapshot>(endpoint)
        if (request === generation) accept(data)
        return
      } catch (err) {
        if (request !== generation || (err as ApiError).status !== 503) throw err
        // A different administrator may have started maintenance.
        maintenance.value = true
      }
    }
    const progress = await apiGet<{ operation?: Operation }>(endpoint + '/progress')
    if (request !== generation) return
    operation.value = progress.operation
    if (operation.value?.status === 'running' || recovery.value) return
    const data = await apiGet<Snapshot>(endpoint)
    if (request === generation) accept(data)
  } catch (err) {
    if (request === generation) error.value = err instanceof Error ? err.message : t('space.loadFailed')
  } finally {
    if (request === generation) {
      loading.value = false
      if (maintenance.value && !recovery.value) timer = setTimeout(refresh, 2000)
    }
  }
}
watch(maintenance, value => emit('maintenance', value))
watch(() => [props.active, props.canManage], () => {
  stopPolling()
  if (!props.canManage) {
    operation.value = undefined
    report.value = undefined
    history.value = []
    archive.value = maintenance.value = false
    error.value = ''
  }
  void refresh()
}, { immediate: true })
onBeforeUnmount(stopPolling)
defineExpose({ refresh })

async function confirmChange(item?: Operation) {
  const data = report.value
  if (unavailable.value || !data || (item ? !item.retained || item.status !== 'success' : !!blocker.value)) return
  const request = generation
  const keepCopy = archive.value && data.canArchive
  const title = t(item ? 'space.release' : 'space.run')
  const message = item
    ? [t('space.confirmRelease', { id: item.id, size: bytes(item.beforeBytes) }), t(item.archived ? 'space.keepCopy' : 'space.noCopy')]
    : [t('space.risk'), t('space.confirmRun', { required: bytes(data.requiredBytes), free: bytes(data.freeBytes) }),
       t('space.retainedNote'), keepCopy ? t('space.copyTo', { dir: data.backupDir }) : t('space.unarchived')]
  action.value = item?.id || 'run'
  let checkProgress = false
  try {
    try {
      await confirmAction({ title, message: message.join(' '), confirmText: title, cancelText: t('common.cancel'), type: item ? 'error' : 'warning' })
    } catch {
      return
    }
    if (request !== generation || !active.value) return
    if (item) {
      const data = await apiPost<Snapshot>(endpoint + '/release', { confirm: true, id: item.id })
      if (request === generation) accept(data)
    } else {
      operation.value = undefined
      maintenance.value = true
      await apiPost(endpoint + '/run', { confirm: true, archive: keepCopy })
      checkProgress = true
    }
  } catch (err) {
    if (request !== generation) return
    checkProgress = (err as ApiError).status === 503
    maintenance.value = checkProgress
    if (!checkProgress) error.value = err instanceof Error ? err.message : t('space.actionFailed')
  } finally {
    if (request === generation) {
      action.value = ''
      if (checkProgress) void refresh()
    }
  }
}
</script>

<style scoped>
.space-panel {
  min-width: 0;
  padding: 16px;
  border: 1px solid var(--aifar-border);
  border-radius: var(--aifar-radius-lg);
}
header, .actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
h2, h3 { margin: 0; font-size: 16px; color: var(--aifar-ink); }
h3 { margin-top: 16px; font-size: 14px; }
p, .el-alert, .actions, .history { margin: 8px 0 0; }
p, dt { color: var(--aifar-text-secondary); line-height: 1.6; overflow-wrap: anywhere; }
.danger { color: var(--el-color-danger); font-weight: 600; }
dl {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 208px), 1fr));
  gap: 12px 16px;
  margin: 12px 0;
}
dd { margin: 4px 0 0; font-weight: 600; }
dd, td { font-variant-numeric: tabular-nums; }
.el-checkbox { height: auto; white-space: normal; }
.history { overflow-x: auto; }
table { width: 100%; border-collapse: collapse; }
th, td { text-align: left; vertical-align: top; padding: 12px; border-bottom: 1px solid var(--aifar-border-soft); }
th { background: var(--aifar-surface-subtle); }
td { min-width: 120px; }
td:first-child { white-space: nowrap; }
td p { margin: 4px 0; }
</style>

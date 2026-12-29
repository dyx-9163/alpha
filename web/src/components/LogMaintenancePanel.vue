<template>
  <el-alert v-if="!canManage" :title="disabledReason" type="warning" :closable="false" show-icon />
  <div v-else class="log-maintenance" v-loading="!report && !loadError">
    <el-alert v-if="loadError || actionError" :title="loadError || actionError" type="error" :closable="false" show-icon />
    <template v-if="report && draft && state">
      <section class="log-block">
        <header>
          <h2>{{ t('settings.retention') }}</h2>
          <div class="head-actions">
            <el-button v-if="dirty" :disabled="!!busy" @click="resetDraft">{{ t('common.cancel') }}</el-button>
            <el-button type="primary" :disabled="!dirty || !!validationError || unavailable" :loading="busy === 'save'" @click="act('save')">
              {{ t('common.save') }}
            </el-button>
          </div>
        </header>
        <el-form label-position="top" :disabled="!!busy" class="policy-fields" @submit.prevent>
          <el-form-item :label="t('retention.schedule')">
            <el-switch v-model="draft.enabled" />
          </el-form-item>
          <el-form-item :label="t('retention.time')">
            <el-input v-model="draft.time" type="time" />
          </el-form-item>
          <el-form-item :label="t('retention.mode')">
            <el-select :model-value="draft.mode || 'conservative'" @change="setMode">
              <el-option v-for="mode in modes" :key="mode" :value="mode" :label="t('retention.mode.' + mode)" />
            </el-select>
          </el-form-item>
          <el-form-item v-for="field in fields" :key="field.key" :label="t('retention.' + field.key)">
            <el-input-number v-model="draft[field.key]" :min="field.min" :max="field.max" :step="1" step-strictly controls-position="right" />
          </el-form-item>
          <el-form-item :label="t('retention.extended')">
            <el-switch v-model="draft.extended" :disabled="!draft.taskDays" />
          </el-form-item>
        </el-form>
        <p v-if="validationError" class="error" role="alert">{{ validationError }}</p>
        <p v-else-if="dirty" class="notice">{{ t('retention.unsaved') }}</p>
        <p>{{ t('retention.tip.' + (draft.mode || 'conservative')) }}</p>
        <p>{{ t('retention.scope') }}</p>
        <p>{{ t('retention.extendedScope') }}</p>
        <p>{{ t('retention.windowNote') }}</p>
        <p v-if="inProgress" class="notice">{{ t('retention.nextPolicy') }}</p>
        <p>{{ t('retention.serverTime') }} {{ timestamp(report.serverTime) }} · {{ t('retention.nextRun') }} {{ timestamp(report.nextRunAt) }}</p>
      </section>

      <section class="log-block">
        <header>
          <h2>{{ t('retention.progress') }} <StatusTag :status="state.status" :label="t('retention.status.' + state.status)" /></h2>
          <div class="head-actions">
            <el-button v-if="canStart" :disabled="dirty || unavailable || !!validationError" :loading="busy === 'run'" @click="act('run')">
              {{ t('settings.runRetentionCleanup') }}
            </el-button>
            <el-button v-if="canPause" :disabled="unavailable" :loading="busy === 'pause'" @click="act('pause')">
              {{ t('retention.pause') }}
            </el-button>
            <template v-if="canResume">
              <el-button :disabled="unavailable" :loading="busy === 'resume'" @click="act('resume')">{{ t('retention.resume') }}</el-button>
              <el-button type="danger" plain :disabled="unavailable" :loading="busy === 'discard'" @click="act('discard')">{{ t('retention.discard') }}</el-button>
            </template>
          </div>
        </header>
        <p>{{ t('retention.space') }}</p>
        <template v-if="state.status !== 'idle'">
          <p v-if="state.taskId">
            {{ state.trigger ? t('retention.trigger.' + state.trigger) : t('retention.task') }}
            <router-link :to="{ path: '/tasks', query: { taskId: state.taskId } }">{{ state.taskId }}</router-link>
          </p>
          <p v-if="state.reason" :class="{ error: state.status === 'failed' }">{{ t('retention.reason.' + state.reason) }}</p>
          <dl class="facts">
            <div v-for="item in details" :key="item.label"><dt>{{ item.label }}</dt><dd>{{ item.value }}</dd></div>
          </dl>
          <template v-if="report.live && canPause">
            <dl class="counts">
              <div><dt>{{ t('retention.rate') }}</dt><dd>{{ t('retention.rowsSec', { count: report.live.rowsPerSecond }) }}</dd></div>
              <div><dt>{{ t('retention.eta') }}</dt><dd>{{ eta }}</dd></div>
              <div><dt>{{ t('retention.nextBatch') }}</dt><dd>{{ report.live.limit || '—' }}</dd></div>
              <div><dt>{{ t('retention.pacing') }}</dt><dd>{{ t('retention.pace.' + (report.live.reason || 'normal')) }}</dd></div>
            </dl>
            <p>{{ t('retention.timing', { wait: report.live.queueMs, work: report.live.transactionMs, sleep: report.live.sleepMs }) }}</p>
          </template>
          <h3>{{ t('retention.deleted', { count: totalDeleted }) }}</h3>
          <dl class="counts">
            <div v-for="table in runTables" :key="table"><dt>{{ tableLabel(table) }}</dt><dd>{{ state.deleted?.[table] ?? 0 }}</dd></div>
          </dl>
        </template>
      </section>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { apiGet, apiPost, apiPut, type ApiError } from '../api/client'
import { confirmAction } from '../composables/useConfirmAction'
import { useI18n } from '../i18n'
import StatusTag from './StatusTag.vue'

const modes = ['conservative', 'smart', 'fast'] as const
type Mode = typeof modes[number]
type Policy = {
  mode?: Mode
  extended?: boolean
  enabled: boolean
  time: string
  auditDays: number
  taskDays: number
  batchSize: number
  intervalMs: number
  maxMinutes: number
}
type Retention = {
  live?: {
    limit: number
    sleepMs: number
    queueMs: number
    transactionMs: number
    rowsPerSecond: number
    etaSeconds?: number
    reason?: string
  }
  policy: Policy
  serverTime: string
  nextRunAt?: string
  state: {
    status: 'idle' | 'pending' | 'running' | 'pausing' | 'paused' | 'failed' | 'success'
    taskId?: string
    trigger?: 'manual' | 'scheduled'
    reason?: 'manual' | 'window' | 'interrupted' | 'error' | 'lowDisk' | 'busy' | 'policy'
    runPolicy?: Policy
    startedAt?: string
    updatedAt?: string
    auditCutoff?: string
    taskCutoff?: string
    table?: string
    scanned: number
    deleted: Record<string, number>
  }
}
type Action = 'run' | 'save' | 'resume' | 'pause' | 'discard'
const props = defineProps<{ active: boolean, canManage: boolean, disabledReason: string }>()
const emit = defineEmits<{ recheckSpace: [] }>()
const { t } = useI18n()
const endpoint = '/maintenance/retention'
const fields = computed(() => [
  { key: 'auditDays', min: 0, max: 3650 },
  { key: 'taskDays', min: 0, max: 3650 },
  { key: 'batchSize', min: 10, max: 500 },
  { key: 'intervalMs', min: draft.value?.mode === 'fast' ? 0 : 5, max: 5000 },
  { key: 'maxMinutes', min: 1, max: 720 }
] as const)
const baseTables = ['audit_logs', 'tasks', 'task_logs', 'task_steps', 'task_targets', 'status_snapshot_history', 'alert_events']
const tables = [...baseTables, 'alerts', 'operation_locks', 'aifar_orchestration_locks', 'diagnostic_exports', 'app_backups']
const runTables = computed(() => state.value?.runPolicy?.extended && state.value.runPolicy.taskDays ? tables : baseTables)
const report = ref<Retention>()
const draft = ref<Policy>()
const state = computed(() => report.value?.state)
const dirty = computed(() => {
  const saved = report.value?.policy
  return !!saved && !!draft.value && (Object.keys(draft.value) as (keyof Policy)[]).some(key => draft.value?.[key] !== saved[key])
})
function setMode(mode: Mode) {
  if (!draft.value) return
  draft.value.mode = mode
  draft.value.batchSize = mode === 'conservative' ? 200 : 500
  draft.value.intervalMs = { conservative: 25, smart: 5, fast: 1 }[mode]
}
const eta = computed(() => {
  const seconds = report.value?.live?.etaSeconds
  if (!seconds) return '—'
  return seconds < 60 ? t('retention.seconds', { count: seconds }) : t('retention.minutes', { count: Math.ceil(seconds / 60) })
})
const validationError = computed(() => {
  const p = draft.value
  if (!p) return ''
  if (!/^([01]\d|2[0-3]):[0-5]\d$/.test(p.time)) return t('retention.invalidTime')
  for (const { key, min, max } of fields.value) {
    if (!Number.isInteger(p[key]) || p[key] < min || p[key] > max) {
      return t('retention.invalidRange', { field: t('retention.' + key), min, max })
    }
  }
  return p.auditDays || p.taskDays ? '' : t('retention.emptyScope')
})
const canStart = computed(() => state.value?.status === 'idle' || state.value?.status === 'success')
const canPause = computed(() => state.value?.status === 'pending' || state.value?.status === 'running')
const canResume = computed(() => state.value?.status === 'paused' || state.value?.status === 'failed')
const inProgress = computed(() => canPause.value || state.value?.status === 'pausing' || canResume.value)
watch(inProgress, () => emit('recheckSpace'))
const totalDeleted = computed(() => Object.values(state.value?.deleted ?? {}).reduce((sum, count) => sum + count, 0))

function timestamp(value?: string) {
  // Retain the server's UTC offset even when the browser is in a different time zone.
  return value ? value.replace('T', ' ').replace(/\.\d+/, '') : '—'
}
function tableLabel(table?: string) {
  if (!table) return '—'
  return tables.includes(table) || table === 'done' ? t('retention.table.' + table) : table
}
const details = computed(() => [
  { label: t('retention.runMode'), value: t('retention.mode.' + (state.value?.runPolicy?.mode || 'conservative')) },
  { label: t('retention.started'), value: timestamp(state.value?.startedAt) },
  { label: t('retention.updated'), value: timestamp(state.value?.updatedAt) },
  { label: t('retention.auditCutoff'), value: timestamp(state.value?.auditCutoff) },
  { label: t('retention.taskCutoff'), value: timestamp(state.value?.taskCutoff) },
  { label: t('retention.currentTable'), value: tableLabel(state.value?.table) },
  { label: t('retention.scanned'), value: state.value?.scanned ?? 0 }
])

const busy = ref<Action>()
const loadError = ref('')
const actionError = ref('')
const unavailable = computed(() => !props.canManage || !props.active || !!busy.value || !!loadError.value)
let timer: ReturnType<typeof setTimeout> | undefined
let generation = 0
let disposed = false

function resetDraft() {
  draft.value = report.value && { ...report.value.policy }
}
function accept(response: Retention, saved = false) {
  const syncForm = saved || !dirty.value
  report.value = response
  if (syncForm) resetDraft()
  loadError.value = ''
}
function stopPolling() {
  clearTimeout(timer)
  generation++
}
function scheduleRefresh() {
  if (props.active && props.canManage) {
    timer = setTimeout(refresh, canPause.value || state.value?.status === 'pausing' ? 3000 : 30000)
  }
}
async function refresh() {
  if (disposed || !props.active || !props.canManage || busy.value) return
  stopPolling()
  const request = generation
  try {
    const data = await apiGet<Retention>(endpoint)
    if (request === generation) accept(data)
  } catch (error) {
    if (request !== generation) return
    if ((error as ApiError).status === 503) emit('recheckSpace')
    loadError.value = error instanceof Error ? error.message : t('retention.loadFailed')
  } finally {
    if (request === generation) scheduleRefresh()
  }
}
watch(() => [props.active, props.canManage], () => {
  stopPolling()
  if (!props.canManage) {
    report.value = undefined
    draft.value = undefined
    loadError.value = ''
    actionError.value = ''
  }
  void refresh()
}, { immediate: true })
onBeforeUnmount(() => {
  disposed = true
  stopPolling()
})
defineExpose({ refresh })

function confirmMessage(action: Action, policy: Policy) {
  if (action === 'pause' || (action === 'save' && !policy.enabled)) return ''
  if (action === 'discard') return t('retention.confirmDiscard')
  const cutoff = action === 'resume'
  const days = (count: number) => count ? t('settings.days', { count }) : t('retention.skip')
  const scope = cutoff
    ? t('retention.resumeScope', { audit: timestamp(state.value?.auditCutoff), task: timestamp(state.value?.taskCutoff) })
    : t('retention.runScope', { audit: days(policy.auditDays), task: days(policy.taskDays) })
  return [
    action === 'save' ? t('retention.confirmSchedule', { time: policy.time }) : '',
    scope,
    (cutoff ? state.value?.runPolicy : policy)?.extended && (cutoff ? state.value?.runPolicy?.taskDays : policy.taskDays)
      ? t('retention.extendedScope') : '',
    action === 'save' && inProgress.value ? t('retention.nextPolicy') : '',
    t('retention.space')
  ].filter(Boolean).join(' ')
}

async function act(action: Action) {
  if (unavailable.value || !report.value || !draft.value) return
  const allowed = {
    save: dirty.value && !validationError.value,
    run: canStart.value && !dirty.value && !validationError.value,
    pause: canPause.value,
    resume: canResume.value,
    discard: canResume.value
  }
  if (!allowed[action]) return
  const policy = { ...draft.value }
  busy.value = action
  stopPolling()
  const request = generation
  let reload = false
  actionError.value = ''
  try {
    const message = confirmMessage(action, policy)
    if (message) {
      const title = t(action === 'save' ? 'common.save' : action === 'run' ? 'settings.runRetentionCleanup' : 'retention.' + action)
      try {
        await confirmAction({ message, title, confirmText: title, cancelText: t('common.cancel') })
      } catch {
        return
      }
    }
    if (request !== generation || !props.canManage || !props.active) return
    if (action === 'run' || action === 'resume') {
      const result = await apiPost<{ taskId: string, status: 'pending' | 'running' }>(endpoint + '/' + action)
      if (request !== generation) return
      ElMessage.success(t('settings.retentionCleanupAccepted'))
      const previous = action === 'resume' ? state.value : undefined
      report.value = {
        ...report.value,
        state: { scanned: 0, deleted: {}, runPolicy: policy, ...previous, ...result, trigger: 'manual', reason: undefined }
      }
      reload = true
    } else {
      const updated = action === 'save'
        ? await apiPut<Retention>(endpoint, policy)
        : await apiPost<Retention>(endpoint + '/' + action)
      if (request !== generation) return
      accept(updated, action === 'save')
      if (action === 'save') ElMessage.success(t('retention.saved'))
    }
  } catch (error) {
    if (request === generation) actionError.value = error instanceof Error ? error.message : t('retention.actionFailed')
  } finally {
    busy.value = undefined
    if (reload || request !== generation) void refresh()
    else scheduleRefresh()
  }
}
</script>

<style scoped>
.log-maintenance {
  min-height: 120px;
  display: grid;
  gap: 12px;
}
.log-block {
  padding: 16px;
  border: 1px solid var(--aifar-border);
  border-radius: var(--aifar-radius-lg);
}
header, h2 {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}
header {
  justify-content: space-between;
  margin-bottom: 12px;
}
h2, h3 {
  color: var(--aifar-ink);
  font-size: 16px;
  margin: 0;
}
h3 {
  font-size: 14px;
  margin-top: 16px;
}
p {
  margin: 8px 0 0;
  color: var(--aifar-text-secondary);
  line-height: 1.6;
  overflow-wrap: anywhere;
}
.notice, a { color: var(--aifar-primary-strong); }
.error { color: var(--el-color-danger); }
.policy-fields, dl {
  display: grid;
  gap: 12px 16px;
  grid-template-columns: repeat(4, minmax(0, 1fr));
}
.policy-fields :deep(.el-form-item) { margin: 0; }
.policy-fields :deep(.el-input-number) { width: 100%; }
dl { margin: 12px 0 0; }
.facts { grid-template-columns: repeat(3, minmax(0, 1fr)); }
.counts {
  padding: 12px;
  background: var(--aifar-surface-subtle);
  border-radius: var(--aifar-radius);
}
dt { color: var(--aifar-text-secondary); }
dd {
  margin: 4px 0 0;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}
@media (max-width: 1080px) {
  .policy-fields, dl, .facts { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
@media (max-width: 640px) {
  .policy-fields, dl, .facts { grid-template-columns: minmax(0, 1fr); }
}
</style>

<template>
  <div class="settings-block">
    <label>{{ t('settings.dataMaintenance') }}</label>
    <KeyValueGrid :items="maintenanceItems" class="backup-grid" />
    <div class="backup-toolbar">
      <el-tooltip :content="disabledReason" :disabled="canManage" placement="top">
        <span>
          <el-button :loading="backupRunning" :disabled="!canManage" @click="runDatabaseBackup">
            {{ t('settings.runDatabaseBackup') }}
          </el-button>
        </span>
      </el-tooltip>
      <el-button type="primary" plain :loading="estimating" :disabled="!canManage || backupRunning || !!lightTask" @click="previewLight">
        {{ t('settings.lightBackup') }}
      </el-button>
    </div>
    <div v-if="canManage && light" class="light-preview">
      <KeyValueGrid :items="lightItems" />
      <p>{{ t('settings.lightScope', { audit: light.auditDays, tasks: light.taskDays }) }}</p>
      <p>{{ t('settings.lightNotice') }}</p>
      <el-alert v-if="light.freeBytes < light.requiredBytes" type="warning" :closable="false" :title="t('settings.lightLow')" />
      <div class="backup-toolbar">
        <el-button type="primary" :loading="backupRunning" :disabled="estimating || light.freeBytes < light.requiredBytes" @click="createLight">
          {{ t('settings.lightConfirm') }}
        </el-button>
        <el-button :disabled="backupRunning" @click="light = undefined">{{ t('common.cancel') }}</el-button>
      </div>
    </div>
    <p v-if="lightTask && canManage" role="status">{{ t('settings.lightRunning', { id: lightTask }) }}</p>
    <DataTable
      class="backup-table"
      :rows="backups as unknown as Record<string, unknown>[]"
      :columns="backupColumns"
      :title="t('settings.databaseBackups')"
      row-key="name"
      :height="260"
      :loading="backupsLoading"
      :fit="false"
      :table-width="1170"
    >
      <template #toolbar>
        <el-button size="small" :disabled="!canManage" @click="refresh">{{ t('common.refresh') }}</el-button>
      </template>
      <template #size="{ row }">
        {{ formatBytes(row.size) }}
      </template>
      <template #createdAt="{ row }">
        {{ formatDate(row.createdAt) }}
      </template>
      <template #action="{ row }">
        <div class="backup-actions">
          <el-tooltip :content="disabledReason" :disabled="canManage" placement="top">
            <span>
              <el-button size="small" :disabled="!canManage" @click="verifyBackup(row.name)">
                {{ t('common.check') }}
              </el-button>
            </span>
          </el-tooltip>
          <el-tooltip :content="disabledReason" :disabled="canManage" placement="top">
            <span>
              <el-button size="small" :disabled="!canManage" @click="downloadBackup(row.name)">
                {{ t('common.download') }}
              </el-button>
            </span>
          </el-tooltip>
          <ConfirmAction
            :message="t('settings.confirmDeleteBackup', { name: row.name })"
            :disabled="!canManage"
            type="warning"
            @confirm="deleteBackup(row.name)"
          >
            <template #default="{ confirm }">
              <el-tooltip :content="disabledReason" :disabled="canManage" placement="top">
                <span>
                  <el-button size="small" type="danger" :disabled="!canManage" @click="confirm">
                    {{ t('common.delete') }}
                  </el-button>
                </span>
              </el-tooltip>
            </template>
          </ConfirmAction>
        </div>
      </template>
    </DataTable>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { apiDelete, apiDownload, apiGet, apiPost } from '../api/client'
import { useI18n } from '../i18n'
import ConfirmAction from './ConfirmAction.vue'
import DataTable from './DataTable.vue'
import KeyValueGrid from './KeyValueGrid.vue'

const props = defineProps<{
  backupDir?: string
  canManage: boolean
  disabledReason: string
}>()

type DatabaseBackup = {
  name: string
  path: string
  size: number
  sha256: string
  createdAt: string
}

const { t } = useI18n()
const backupRunning = ref(false)
type LightPlan = {
  auditDays: number
  taskDays: number
  estimatedBytes: number
  requiredBytes: number
  freeBytes: number
}
const lightURL = '/maintenance/database-backup/light'
const estimating = ref(false)
const light = ref<LightPlan>()
const lightTask = ref('')
const lightItems = computed(() => [
  { key: 'estimate', label: t('settings.lightEstimate'), value: formatBytes(light.value?.estimatedBytes) },
  { key: 'needed', label: t('settings.lightRequired'), value: formatBytes(light.value?.requiredBytes) },
  { key: 'free', label: t('settings.lightFree'), value: formatBytes(light.value?.freeBytes) }
])
let timer: number | undefined
let closed = false
function stopPolling() {
  window.clearTimeout(timer)
  light.value = undefined
  lightTask.value = ''
}
onUnmounted(() => { closed = true; stopPolling() })
watch(() => props.canManage, allowed => {
  if (!allowed) stopPolling()
})

async function previewLight() {
  if (!props.canManage || estimating.value || lightTask.value) return
  light.value = undefined
  estimating.value = true
  try {
    const plan = await apiGet<LightPlan>(lightURL)
    if (!closed && props.canManage) light.value = plan
  } catch (err) {
    ElMessage.error(err instanceof Error ? err.message : t('settings.lightFailed'))
  } finally {
    estimating.value = false
  }
}

async function followLight(id: string) {
  if (closed || !props.canManage || lightTask.value !== id) return
  try {
    const { task } = await apiGet<{ task: { status: string } }>(`/tasks/${encodeURIComponent(id)}/progress`)
    if (closed || lightTask.value !== id) return
    if (task.status === 'running' || task.status === 'pending') {
      timer = window.setTimeout(() => void followLight(id), 2500)
      return
    }
    stopPolling()
    if (task.status === 'success') {
      ElMessage.success(t('settings.lightDone'))
      await refresh()
    } else ElMessage.error(t('settings.lightFailed'))
  } catch {
    stopPolling()
    if (!closed) ElMessage.warning(t('settings.lightTrack', { id }))
  }
}

async function createLight() {
  const plan = light.value
  if (!props.canManage || !plan || backupRunning.value || estimating.value || plan.freeBytes < plan.requiredBytes) return
  backupRunning.value = true
  try {
    const query = new URLSearchParams({ confirm: 'true', auditDays: String(plan.auditDays), taskDays: String(plan.taskDays) })
    const { taskId } = await apiPost<{ taskId: string }>(`${lightURL}?${query}`)
    if (!closed && props.canManage) {
      lightTask.value = taskId
      timer = window.setTimeout(() => void followLight(taskId), 1500)
    }
  } catch (err) {
    ElMessage.error(err instanceof Error ? err.message : t('settings.lightFailed'))
  } finally {
    light.value = undefined
    backupRunning.value = false
  }
}

const backupsLoading = ref(false)
const backups = ref<DatabaseBackup[]>([])

const maintenanceItems = computed(() => [
  { key: 'databaseBackupDir', label: t('settings.databaseBackupDir'), value: props.backupDir }
])
const backupColumns = computed(() => [
  { prop: 'name', label: t('settings.backupName'), width: 280 },
  { prop: 'size', label: t('settings.backupSize'), width: 110, slot: 'size' },
  { prop: 'sha256', label: t('settings.backupChecksum'), width: 360 },
  { prop: 'createdAt', label: t('common.time'), width: 190, slot: 'createdAt' },
  { label: t('common.operation'), width: 230, slot: 'action' }
])

async function refresh() {
  if (!props.canManage) {
    backups.value = []
    return
  }
  backupsLoading.value = true
  try {
    const res = await apiGet<{ items?: DatabaseBackup[] }>('/maintenance/database-backups')
    backups.value = Array.isArray(res.items) ? res.items : []
  } catch {
    backups.value = []
  } finally {
    backupsLoading.value = false
  }
}

async function runDatabaseBackup() {
  if (!props.canManage) {
    ElMessage.warning(props.disabledReason)
    return
  }
  backupRunning.value = true
  try {
    await apiPost('/maintenance/database-backup/run')
    ElMessage.success(t('settings.databaseBackupAccepted'))
    window.setTimeout(() => void refresh(), 800)
  } catch (err) {
    ElMessage.error(err instanceof Error ? err.message : t('settings.databaseBackupFailed'))
  } finally {
    backupRunning.value = false
  }
}

async function deleteBackup(name: unknown) {
  if (!props.canManage || typeof name !== 'string') {
    ElMessage.warning(props.disabledReason)
    return
  }
  try {
    await apiDelete('/maintenance/database-backups', { names: [name] })
    ElMessage.success(t('settings.backupDeleted'))
    await refresh()
  } catch (err) {
    ElMessage.error(err instanceof Error ? err.message : t('settings.backupDeleteFailed'))
  }
}

async function downloadBackup(name: unknown) {
  if (!props.canManage || typeof name !== 'string') {
    ElMessage.warning(props.disabledReason)
    return
  }
  try {
    const file = await apiDownload(`/maintenance/database-backups/${encodeURIComponent(name)}/download`)
    const url = URL.createObjectURL(file.blob)
    const link = document.createElement('a')
    link.href = url
    link.download = file.filename || name
    document.body.appendChild(link)
    link.click()
    link.remove()
    URL.revokeObjectURL(url)
    ElMessage.success(t('settings.backupDownloadStarted'))
  } catch (err) {
    ElMessage.error(err instanceof Error ? err.message : t('settings.backupDownloadFailed'))
  }
}

async function verifyBackup(name: unknown) {
  if (!props.canManage || typeof name !== 'string') {
    ElMessage.warning(props.disabledReason)
    return
  }
  try {
    await apiPost(`/maintenance/database-backups/${encodeURIComponent(name)}/verify`)
    ElMessage.success(t('settings.backupVerifyAccepted'))
  } catch (err) {
    ElMessage.error(err instanceof Error ? err.message : t('settings.backupVerifyFailed'))
  }
}

function formatBytes(value: unknown) {
  const bytes = Number(value)
  if (!Number.isFinite(bytes) || bytes < 0) {
    return '-'
  }
  if (bytes < 1024) {
    return `${bytes} B`
  }
  if (bytes < 1024 * 1024) {
    return `${(bytes / 1024).toFixed(1)} KiB`
  }
  if (bytes >= 1024 ** 3) return `${(bytes / 1024 ** 3).toFixed(2)} GiB`
  return `${(bytes / 1024 / 1024).toFixed(1)} MiB`
}

function formatDate(value: unknown) {
  if (!value) {
    return '-'
  }
  const date = new Date(String(value))
  if (Number.isNaN(date.getTime())) {
    return String(value)
  }
  return date.toLocaleString()
}

onMounted(refresh)
defineExpose({ refresh })
</script>

<style scoped>
.settings-block {
  margin-bottom: 0;
  padding: 12px;
  border: 1px solid var(--aifar-border-soft);
  border-radius: var(--aifar-radius-lg);
  background: #fbfdff;
}

.settings-block label {
  display: block;
  margin-bottom: 8px;
  color: var(--aifar-ink);
  font-weight: 800;
}

.backup-grid {
  grid-template-columns: minmax(150px, 180px) minmax(0, 1fr);
}

.backup-toolbar {
  margin-top: 12px;
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.light-preview {
  margin-top: 12px;
  padding: 12px;
  border: 1px solid var(--aifar-border-soft);
  border-radius: var(--aifar-radius-md);
}
.light-preview p {
  margin: 8px 0;
  line-height: 20px;
}

.backup-table {
  height: 300px;
  margin-top: 12px;
  border: 1px solid var(--aifar-border-soft);
  border-radius: var(--aifar-radius-md);
  overflow: hidden;
}

.backup-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}

@media (max-width: 720px) {
  .backup-grid {
    grid-template-columns: 120px minmax(0, 1fr);
  }
}
</style>

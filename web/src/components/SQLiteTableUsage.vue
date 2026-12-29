<template>
  <section class="table-usage">
    <header>
      <h2>{{ t('tableUsage.title') }}</h2>
      <el-button :loading="loading" :disabled="!active" @click="analyze">{{ t('tableUsage.analyze') }}</el-button>
    </header>
    <p>{{ t('tableUsage.description') }}</p>
    <el-alert v-if="error" :title="error" type="error" :closable="false" show-icon />
    <template v-if="report">
      <p aria-live="polite">
        {{ t('tableUsage.time', { at: timestamp(report.at) }) }} ·
        {{ report.previousAt ? t('tableUsage.previous', { at: timestamp(report.previousAt) }) : t('tableUsage.baseline') }}
      </p>
      <div class="scroll" tabindex="0">
        <table :aria-label="t('tableUsage.title')">
          <thead>
            <tr>
              <th scope="col">#</th>
              <th v-for="field in columns" :key="field" scope="col">{{ t('tableUsage.' + field) }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(row, index) in report.tables" :key="row.name">
              <td>{{ index + 1 }}</td>
              <th scope="row"><code>{{ row.name }}</code></th>
              <td class="size">
                <span aria-hidden="true" :style="{ width: (100 * row.bytes / largest) + '%' }" />
                <b>{{ row.estimated ? '≈ ' : '' }}{{ size(row.bytes) }}</b>
              </td>
              <td>{{ row.estimated ? '≈ ' : '' }}{{ row.rows.toLocaleString() }}</td>
              <td>{{ rate(row) }}</td>
              <td>{{ row.eligibleBytes == null ? '—' : '≈ ' + size(row.eligibleBytes) }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <p>{{ t('tableUsage.note') }}</p>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { apiGet } from '../api/client'
import { useI18n } from '../i18n'

type Usage = { name: string, rows: number, bytes: number, estimated: boolean, eligibleBytes?: number }
type Report = { at: string, previousAt?: string, previousBytes?: Record<string, number>, tables: Usage[] }
const props = defineProps<{ active: boolean }>()
const { t } = useI18n()
const columns = ['table', 'size', 'rows', 'rate', 'eligible']
const loading = ref(false)
const report = ref<Report>()
const error = ref('')
const largest = computed(() => report.value?.tables[0]?.bytes || 1)

function timestamp(value: string) {
  return value.replace('T', ' ').replace(/\.\d+/, '')
}
function size(bytes: number) {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let unit = 0
  while (bytes >= 1024 && unit < units.length - 1) {
    bytes /= 1024
    unit++
  }
  return bytes.toFixed(unit ? 2 : 0) + ' ' + units[unit]
}
function rate(row: Usage) {
  const data = report.value
  const previous = data?.previousBytes?.[row.name]
  if (!data?.previousAt || previous == null) return '—'
  const elapsed = Date.parse(data.at) - Date.parse(data.previousAt)
  if (elapsed <= 0) return '—'
  const delta = row.bytes - previous
  if (!delta) return size(0)
  return '≈ ' + (delta > 0 ? '+' : '−') + size(Math.abs(delta) * 86400000 / elapsed)
}
async function analyze() {
  if (!props.active || loading.value) return
  loading.value = true
  error.value = ''
  try {
    report.value = await apiGet<Report>('/maintenance/space/tables')
  } catch (e) {
    error.value = e instanceof Error ? e.message : t('tableUsage.error')
  } finally {
    loading.value = false
  }
}
</script>

<style scoped>
.table-usage {
  min-width: 0;
  padding: 16px;
  border: 1px solid var(--aifar-border);
  border-radius: var(--aifar-radius-lg);
}
header { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 8px; }
h2 { margin: 0; font-size: 16px; color: var(--aifar-ink); }
p { margin: 8px 0 0; color: var(--aifar-text-secondary); line-height: 1.6; }
.scroll { max-height: 384px; overflow: auto; margin-top: 12px; }
table { width: 100%; border-spacing: 0; font-variant-numeric: tabular-nums; white-space: nowrap; }
td, th { text-align: right; padding: 8px 12px; border-bottom: 1px solid var(--aifar-border); }
thead th { position: sticky; top: 0; z-index: 1; background: var(--aifar-surface-subtle); }
th:nth-child(2) { text-align: left; }
tbody th, b { font-weight: 500; }
.size { min-width: 144px; position: relative; }
.size span { position: absolute; inset: 4px auto 4px 0; background: var(--aifar-primary-strong); opacity: .12; border-radius: 4px; }
.size b { position: relative; }
</style>

<template>
  <el-dialog
    v-model="visible"
    :title="t('servers.replaceNode')"
    width="min(560px, calc(100vw - 32px))"
    :close-on-click-modal="!submitting"
    :close-on-press-escape="!submitting"
    :show-close="!submitting"
    @open="reset"
  >
    <el-alert :title="t('servers.replaceScope')" type="info" :closable="false" show-icon />
    <el-form label-position="top" class="replacement-form" @submit.prevent="submit">
      <el-form-item :label="t('servers.replaceSource')">
        <span>{{ source?.name }} ({{ source?.host }})</span>
      </el-form-item>
      <el-form-item :label="t('servers.replaceTarget')" required>
        <el-select v-model="targetId" filterable :disabled="submitting" :placeholder="t('servers.replaceSelectTarget')">
          <el-option v-for="server in targets" :key="server.id" :label="`${server.name} (${server.host})`" :value="server.id" />
        </el-select>
      </el-form-item>
      <el-checkbox v-model="confirmed" :disabled="submitting" class="replacement-confirm">
        {{ t('servers.replaceConfirm') }}
      </el-checkbox>
    </el-form>
    <template #footer>
      <el-button :disabled="submitting" @click="visible = false">{{ t('common.cancel') }}</el-button>
      <el-button type="primary" :disabled="!source || !targetId || !confirmed" :loading="submitting" @click="submit">
        {{ t('servers.replaceSubmit') }}
      </el-button>
    </template>
  </el-dialog>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { useRouter } from 'vue-router'
import { useI18n } from '../../i18n'
import { replaceServerNode } from '../api'
import type { ServerRecord } from '../types'

const props = defineProps<{ source: ServerRecord | null, servers: ServerRecord[] }>()
const visible = defineModel<boolean>({ required: true })
const router = useRouter()
const { t } = useI18n()
const targetId = ref('')
const confirmed = ref(false)
const submitting = ref(false)
const targets = computed(() => props.servers.filter(server => server.id !== props.source?.id && server.host.toLowerCase() !== props.source?.host.toLowerCase()))

function reset() {
  targetId.value = ''
  confirmed.value = false
}

async function submit() {
  if (!props.source || !targetId.value || !confirmed.value || submitting.value) return
  submitting.value = true
  try {
    const task = await replaceServerNode(props.source.id, targetId.value, confirmed.value)
    visible.value = false
    ElMessage.success(t('servers.replaceQueued'))
    void router.push({ path: '/tasks', query: { taskId: task.taskId } })
  } catch (error) {
    ElMessage.error(error instanceof Error ? error.message : t('servers.replaceFailed'))
  } finally {
    submitting.value = false
  }
}
</script>

<style scoped>
.replacement-form {
  margin-top: 16px;
}

.replacement-form :deep(.el-select) {
  width: 100%;
}

.replacement-confirm {
  height: auto;
  white-space: normal;
  align-items: flex-start;
}
</style>

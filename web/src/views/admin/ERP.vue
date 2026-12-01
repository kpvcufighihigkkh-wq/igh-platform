<template>
  <div>
    <!-- 推送通道已废弃：现场应按“客户来拉”理解，不再维护写客户库的映射与凭据。
         横幅文案来自后端 /erp/status 的 deprecated_note，避免前端硬编码版本信息。 -->
    <n-alert v-if="stats.deprecated" type="warning" class="deprecated-banner" :bordered="false">
      {{ stats.deprecated_note || 'ERP 推送已废弃，仅保留只读拉取 API' }}
    </n-alert>

    <section class="kpi-row">
      <div class="kpi">
        <span class="kpi-label">队列总数</span>
        <span class="kpi-value">{{ stats.total }}</span>
      </div>
      <div class="kpi">
        <span class="kpi-label">待处理</span>
        <span class="kpi-value">{{ stats.pending }}</span>
      </div>
      <div class="kpi">
        <span class="kpi-label">失败</span>
        <span class="kpi-value" :class="{ alarm: stats.failed > 0 }">{{ stats.failed }}</span>
        <n-button v-if="stats.failed > 0" size="tiny" type="warning" class="retry" @click="retry">重试失败</n-button>
      </div>
    </section>

    <n-card size="small" class="queue-card">
      <template #header><span class="panel-title">同步队列</span></template>
      <n-data-table :columns="cols" :data="queue" :bordered="false" size="small" />
    </n-card>
  </div>
</template>

<script setup lang="ts">
import { ref, onMounted, h } from 'vue'
import { NTag } from 'naive-ui'
import http from '../../api/http'
import { tStatus, formatTime } from '../../utils/status'

const stats = ref({
  total: 0,
  pending: 0,
  failed: 0,
  deprecated: false,
  deprecated_note: '',
})
const queue = ref<any[]>([])

// 字段名与后端 model.ERPSyncQueue 的 JSON tag 对齐：
// target / record_id / error_message。早期这里写的是 type / reference_id /
// last_error，队列非空时整列空白，看起来像"没有数据"。
const cols = [
  { title: '目标表', key: 'target', width: 110 },
  { title: '记录ID', key: 'record_id', width: 90 },
  {
    title: '状态',
    key: 'status',
    width: 90,
    render: (r: any) =>
      h(
        NTag,
        {
          type: r.status === 'dead' || r.status === 'failed' ? 'error' : r.status === 'sent' ? 'success' : 'default',
          size: 'small',
        },
        () => tStatus(r.status)
      ),
  },
  { title: '重试次数', key: 'retry_count', width: 80 },
  { title: '错误信息', key: 'error_message', ellipsis: { tooltip: true } },
  {
    title: '下次重试',
    key: 'next_retry_at',
    width: 150,
    render: (r: any) => (r.next_retry_at ? formatTime(r.next_retry_at) : '-'),
  },
  { title: '时间', key: 'created_at', width: 150, render: (r: any) => formatTime(r.created_at) },
]

async function load() {
  try {
    const [sRes, qRes]: any[] = await Promise.all([
      http.get('/erp/status'),
      http.get('/erp/queue?page=1&page_size=50'),
    ])
    stats.value = sRes.data || {
      total: 0,
      pending: 0,
      failed: 0,
      deprecated: false,
      deprecated_note: '',
    }
    queue.value = qRes.data?.items || []
  } catch {}
}

async function retry() {
  await http.post('/erp/retry')
  load()
}

onMounted(load)
</script>

<style scoped>
.deprecated-banner { margin-bottom: 16px; }
.kpi-row {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  background: var(--plate);
  border: 1px solid var(--line);
  border-radius: 2px;
}
.kpi {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 16px 22px;
  position: relative;
}
.kpi + .kpi::before {
  content: '';
  position: absolute;
  left: 0;
  top: 16px;
  bottom: 16px;
  width: 1px;
  background: var(--line-soft);
}
.kpi-label { font-size: 13px; color: var(--steel); }
.kpi-value {
  font-family: var(--font-display);
  font-size: 40px;
  font-weight: 600;
  line-height: 1;
  font-variant-numeric: tabular-nums;
  color: var(--graphite);
}
.kpi-value.alarm { color: var(--alarm); }
.retry { align-self: flex-start; }
.queue-card { margin-top: 16px; }
.panel-title {
  font-family: var(--font-display);
  font-size: 15px;
  font-weight: 600;
  color: var(--steel);
}
</style>

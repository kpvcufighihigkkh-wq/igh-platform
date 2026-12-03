<template>
  <div class="releases">
    <!-- 版本包：上传后由边端心跳按 target_version 拉取 -->
    <n-card size="small" title="版本包">
      <template #header-extra>
        <n-button size="small" type="primary" @click="showUpload = true">上传版本包</n-button>
      </template>
      <n-alert type="info" :bordered="false" style="margin-bottom:12px">
        上传只登记版本；边端要升级还需在下方给节点指定目标版本。边端在下一次心跳拉取并安装，
        升级期间产线操作会被暂停，请安排在停线窗口。
      </n-alert>
      <n-data-table :columns="releaseCols" :data="releases" :loading="loading" size="small" :bordered="false" />
    </n-card>

    <!-- 节点：勾选后批量指定目标版本（单个节点也是同一入口） -->
    <n-card size="small" title="边端节点升级" style="margin-top:16px">
      <n-space align="center" style="margin-bottom:12px">
        <n-select
          v-model:value="batchVersion"
          :options="versionOpts"
          placeholder="选择目标版本"
          style="width:240px"
          clearable
        />
        <n-button size="small" type="primary" :disabled="!batchVersion || !checkedCodes.length" @click="applyVersion">
          指定给选中节点（{{ checkedCodes.length }}）
        </n-button>
        <n-button size="small" :loading="loading" @click="loadAll">刷新</n-button>
      </n-space>
      <n-data-table
        :columns="nodeCols"
        :data="nodes"
        :loading="loading"
        :row-key="(row: any) => row.code"
        :checked-row-keys="checkedCodes"
        size="small"
        :bordered="false"
        @update:checked-row-keys="(keys: any) => (checkedCodes = keys)"
      />
    </n-card>

    <!-- 升级记录：由边端上报的结果落库 -->
    <n-card size="small" title="升级记录" style="margin-top:16px">
      <n-data-table :columns="logCols" :data="logs" :loading="loading" size="small" :bordered="false" />
    </n-card>

    <n-modal v-model:show="showUpload" preset="card" title="上传版本包" style="width:520px">
      <n-form label-placement="left" label-width="90">
        <n-form-item label="版本号">
          <n-input v-model:value="upload.version" placeholder="例如 1.2.0（与边端二进制自报版本一致）" />
        </n-form-item>
        <n-form-item label="平台">
          <n-select v-model:value="upload.platform" :options="platformOpts" tag filterable />
        </n-form-item>
        <n-form-item label="文件">
          <input type="file" @change="onFile" />
        </n-form-item>
        <n-form-item label="升级说明">
          <n-input v-model:value="upload.note" type="textarea" :rows="3" placeholder="本版变更，供现场核对" />
        </n-form-item>
      </n-form>
      <template #footer>
        <n-space justify="end">
          <n-button @click="showUpload = false">取消</n-button>
          <n-button type="primary" :loading="uploading" @click="doUpload">上传</n-button>
        </n-space>
      </template>
    </n-modal>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, h } from 'vue'
import { NTag, useMessage, useDialog } from 'naive-ui'
import http from '../../api/http'

const msg = useMessage()
const dialog = useDialog()

const loading = ref(false)
const uploading = ref(false)
const showUpload = ref(false)
const releases = ref<any[]>([])
const nodes = ref<any[]>([])
const logs = ref<any[]>([])
const checkedCodes = ref<string[]>([])
const batchVersion = ref<string | null>(null)
const upload = ref<{ version: string; platform: string; note: string; file: File | null }>({
  version: '',
  platform: 'linux-amd64',
  note: '',
  file: null,
})

// 平台只是元数据（边端按版本拉取，不按平台匹配）；允许自定义。
const platformOpts = [
  { label: 'linux-amd64', value: 'linux-amd64' },
  { label: 'windows-amd64', value: 'windows-amd64' },
  { label: 'linux-arm64', value: 'linux-arm64' },
]

const versionOpts = computed(() =>
  releases.value.map((r) => ({ label: `${r.version}（${r.platform}）`, value: r.version })),
)

function fmtSize(n: number) {
  if (!n) return '-'
  return n >= 1024 * 1024 ? `${(n / 1024 / 1024).toFixed(1)} MB` : `${(n / 1024).toFixed(0)} KB`
}
function fmtTime(s?: string) {
  return s ? new Date(s).toLocaleString('zh-CN', { hour12: false }) : '-'
}
function statusTag(status: string) {
  const type = status === 'success' ? 'success' : status === 'failed' ? 'error' : 'info'
  return h(NTag, { size: 'small', type, bordered: false }, { default: () => status || '-' })
}

const releaseCols = [
  { title: '版本', key: 'version', width: 140 },
  { title: '平台', key: 'platform', width: 140 },
  { title: '文件名', key: 'file_name', ellipsis: { tooltip: true } },
  { title: '大小', key: 'file_size', width: 90, render: (r: any) => fmtSize(r.file_size) },
  { title: '上传时间', key: 'created_at', width: 170, render: (r: any) => fmtTime(r.created_at) },
  { title: '说明', key: 'release_note', ellipsis: { tooltip: true } },
  {
    title: '操作',
    key: 'actions',
    width: 80,
    render: (r: any) =>
      h(
        'a',
        {
          style: 'color: var(--error-color, #d03050); cursor: pointer',
          onClick: () => confirmDelete(r),
        },
        '删除',
      ),
  },
]

const nodeCols = [
  { type: 'selection' as const },
  { title: '编码', key: 'code', width: 160 },
  { title: '名称', key: 'name', ellipsis: { tooltip: true } },
  { title: '当前版本', key: 'version', width: 110, render: (r: any) => r.version || '-' },
  { title: '目标版本', key: 'target_version', width: 110, render: (r: any) => r.target_version || '-' },
  {
    title: '状态',
    key: 'status',
    width: 90,
    render: (r: any) =>
      h(NTag, { size: 'small', type: r.status === 'online' ? 'success' : 'default', bordered: false }, { default: () => (r.status === 'online' ? '在线' : '离线') }),
  },
  { title: '最近心跳', key: 'last_heartbeat', width: 170, render: (r: any) => fmtTime(r.last_heartbeat) },
]

const logCols = [
  { title: '边端', key: 'edge_code', width: 160 },
  { title: '版本变化', key: 'versions', width: 160, render: (r: any) => `${r.from_version || '?'} → ${r.to_version || '?'}` },
  { title: '状态', key: 'status', width: 110, render: (r: any) => statusTag(r.status) },
  { title: '开始', key: 'started_at', width: 170, render: (r: any) => fmtTime(r.started_at) },
  { title: '结束', key: 'completed_at', width: 170, render: (r: any) => fmtTime(r.completed_at) },
  { title: '错误', key: 'error_message', ellipsis: { tooltip: true } },
]

async function loadAll() {
  loading.value = true
  try {
    const [rRes, nRes, lRes]: any[] = await Promise.all([
      http.get('/releases'),
      http.get('/edge-nodes'),
      http.get('/update-logs'),
    ])
    releases.value = rRes.data || []
    nodes.value = nRes.data || []
    logs.value = lRes.data || []
  } catch (e: any) {
    msg.error('加载升级信息失败：' + (e?.message || e))
  } finally {
    loading.value = false
  }
}

function onFile(e: Event) {
  upload.value.file = (e.target as HTMLInputElement).files?.[0] || null
}

async function doUpload() {
  const u = upload.value
  if (!u.version.trim() || !u.platform || !u.file) {
    msg.warning('版本号、平台、文件都必须填写')
    return
  }
  const fd = new FormData()
  fd.append('version', u.version.trim())
  fd.append('platform', u.platform)
  fd.append('release_note', u.note)
  fd.append('file', u.file)
  uploading.value = true
  try {
    await http.post('/releases/upload', fd)
    msg.success(`版本 ${u.version} 已上传`)
    showUpload.value = false
    upload.value = { version: '', platform: 'linux-amd64', note: '', file: null }
    await loadAll()
  } catch (e: any) {
    msg.error(e?.response?.data?.message || '上传失败')
  } finally {
    uploading.value = false
  }
}

function confirmDelete(row: any) {
  dialog.warning({
    title: '删除版本包',
    content: `确认删除 ${row.version}？已指定该版本的节点会因文件缺失而无法升级。`,
    positiveText: '删除',
    negativeText: '取消',
    onPositiveClick: async () => {
      try {
        await http.delete(`/releases/${row.version}`)
        msg.success('已删除')
        await loadAll()
      } catch (e: any) {
        msg.error(e?.response?.data?.message || '删除失败')
      }
    },
  })
}

async function applyVersion() {
  if (!batchVersion.value) return
  const codes = checkedCodes.value
  if (!codes.length) {
    msg.warning('先勾选要升级的边端节点')
    return
  }
  try {
    await http.post('/edge-nodes-batch/target-version', {
      edge_codes: codes,
      version: batchVersion.value,
    })
    msg.success(`已为 ${codes.length} 个节点指定目标版本 ${batchVersion.value}`)
    await loadAll()
  } catch (e: any) {
    msg.error(e?.response?.data?.message || '指定版本失败')
  }
}

onMounted(loadAll)
</script>

<style scoped>
.releases {
  padding: 4px;
}
</style>

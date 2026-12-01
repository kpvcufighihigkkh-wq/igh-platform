<template>
  <!-- 只在边端二进制注入 window.__IGH_EDGE__ 的页面渲染；
       中心管理端没有这个标记，不会出现任何多余元素 -->
  <template v-if="isEdge">
    <!-- 有待应用配置或校验问题时：底部通栏，必须让人看到 -->
    <div v-if="needsAttention" class="edge-config-banner" :class="{ warn: problems.length > 0 }">
      <div class="bar-main">
        <span class="bar-title">
          {{ problems.length ? '配置下发失败' : '有待应用的现场配置' }}
        </span>
        <span class="bar-meta">
          已生效 v{{ appliedVersion || '无' }}
          <template v-if="pendingVersion"> · 待应用 v{{ pendingVersion }}</template>
        </span>
        <span v-if="pending?.updated_at" class="bar-meta">
          修改于 {{ pending.updated_at }}{{ pending.updated_by ? ` · ${pending.updated_by}` : '' }}
        </span>
      </div>

      <div v-if="problems.length" class="bar-problems">
        {{ problems.join('；') }}
      </div>

      <n-space :size="8" style="flex-shrink:0">
        <n-button v-if="pendingVersion" size="small" type="primary" :loading="applying" @click="askApply">
          应用配置
        </n-button>
        <n-button v-if="pendingVersion" size="small" :loading="discarding" @click="askDiscard">
          放弃
        </n-button>
      </n-space>
    </div>

    <!-- 无待办时只留一个小角标，报告已生效版本，不遮挡产线画面 -->
    <div v-else class="edge-config-chip">
      配置 v{{ appliedVersion || '未应用' }}
    </div>

    <!-- 应用会切换点表并重连 PLC，必须二次确认 -->
    <n-modal v-model:show="showConfirm" preset="card" style="width:420px" :title="confirmTitle">
      <div class="confirm-text">{{ confirmText }}</div>
      <template #footer>
        <n-space justify="end">
          <n-button size="small" @click="showConfirm = false">取消</n-button>
          <n-button size="small" :type="confirmKind === 'apply' ? 'primary' : 'error'"
                    :loading="applying || discarding" @click="doConfirm">
            {{ confirmKind === 'apply' ? '确认应用' : '确认放弃' }}
          </n-button>
        </n-space>
      </template>
    </n-modal>
  </template>
</template>

<script setup lang="ts">
import { computed, onMounted, onBeforeUnmount, ref } from 'vue'
import { useMessage } from 'naive-ui'
import http from '../api/http'

const msg = useMessage()

// 与 router/index.ts 使用同一个标记：边端二进制把类型注入 index.html
const isEdge = typeof (window as any).__IGH_EDGE__ !== 'undefined'

const appliedVersion = ref('')
const pendingVersion = ref('')
const pending = ref<any>(null)
const problems = ref<string[]>([])
const applying = ref(false)
const discarding = ref(false)

const showConfirm = ref(false)
const confirmKind = ref<'apply' | 'discard'>('apply')

// 没有待应用版本也没有问题时不打扰现场，只留角标
const needsAttention = computed(() => !!pendingVersion.value || problems.value.length > 0)

const confirmTitle = computed(() =>
  confirmKind.value === 'apply' ? '应用现场配置' : '放弃待应用配置')

const confirmText = computed(() =>
  confirmKind.value === 'apply'
    ? '应用后立即切换到新点表，PLC 会断开并重连。产线正在运行时请先确认工位处于安全状态。应用成功后页面将自动刷新。'
    : '放弃后本次下发的配置不会生效，当前运行的点表保持不变。中心若继续下发，还会再次出现提示。')

let timer: ReturnType<typeof setInterval> | null = null

async function refresh() {
  if (!isEdge) return
  try {
    const res: any = await http.get('/edge/config')
    const d = res?.data || {}
    appliedVersion.value = d.version || ''
    pending.value = d.pending || null
    pendingVersion.value = d.pending?.version ? String(d.pending.version) : ''
    problems.value = Array.isArray(d.problems) ? d.problems : []
  } catch {
    // 轮询失败保持上一次状态：现场页面不该因为一次抖动而闪出"配置丢失"
  }
}

function askApply() {
  confirmKind.value = 'apply'
  showConfirm.value = true
}

function askDiscard() {
  confirmKind.value = 'discard'
  showConfirm.value = true
}

async function doConfirm() {
  showConfirm.value = false
  if (confirmKind.value === 'apply') {
    applying.value = true
    try {
      await http.post('/edge/config/apply')
      msg.success('配置已应用，正在刷新页面')
      // 配置切换后 PLC 会重连，页面上的设备状态来自旧连接，刷新才能拿到真实结果
      setTimeout(() => window.location.reload(), 800)
    } catch (e: any) {
      msg.error('应用失败：' + (e?.response?.data?.message || e?.message || String(e)))
      await refresh()
    } finally {
      applying.value = false
    }
    return
  }

  discarding.value = true
  try {
    await http.post('/edge/config/discard')
    msg.success('已放弃待应用配置')
    await refresh()
  } catch (e: any) {
    msg.error('放弃失败：' + (e?.response?.data?.message || e?.message || String(e)))
  } finally {
    discarding.value = false
  }
}

onMounted(() => {
  if (!isEdge) return
  refresh()
  // 10s 与中心心跳周期同量级：新版本暂存后最迟一个心跳周期就能看到提示
  timer = setInterval(refresh, 10000)
})

onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
})
</script>

<style scoped>
.edge-config-banner {
  position: fixed; left: 0; right: 0; bottom: 0; z-index: 900;
  display: flex; align-items: center; gap: 16px;
  padding: 10px 18px; background: var(--graphite); color: #f1f0ec;
  border-top: 3px solid var(--igh-red);
  box-shadow: 0 -4px 16px rgba(0, 0, 0, 0.18);
}
.edge-config-banner.warn { border-top-color: #b72e24; }
.bar-main { display: flex; align-items: baseline; gap: 14px; flex-wrap: wrap; min-width: 0; }
.bar-title { font-size: 14px; font-weight: 600; color: #fff; }
.bar-meta { font-size: 12px; color: #c9c7c1; font-family: var(--font-mono); }
.bar-problems {
  flex: 1; min-width: 0; font-size: 12px; color: #ffb4ad;
  white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
}
.edge-config-chip {
  position: fixed; right: 12px; bottom: 10px; z-index: 900;
  background: var(--plate); border: 1px solid var(--line); border-radius: 2px;
  padding: 3px 8px; font-family: var(--font-mono); font-size: 11px; color: var(--steel);
  opacity: 0.85; pointer-events: none;
}
.confirm-text { font-size: 13px; line-height: 1.8; color: var(--steel); }
</style>

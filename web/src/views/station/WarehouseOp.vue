<template>
  <div class="station">
    <header class="station-header">
      <div class="nameplate">
        <span class="nameplate-bar" aria-hidden="true"></span>
        <div class="nameplate-text">
          <h1>仓库工位</h1>
          <span class="nameplate-sub">WAREHOUSE · 仓储区域</span>
        </div>
      </div>
      <div class="header-info">
        <span class="user" v-if="isLoggedIn()">{{ userName }} <n-button text size="tiny" @click="logout">退出</n-button></span>
        <span class="clock">{{ clock }}</span>
      </div>
    </header>
    <ModuleAlert />
    <n-grid :cols="3" :x-gap="12" class="station-body">
      <n-gi :span="2">
        <n-card title="库位状态" size="small">
          <template #header-extra>
            <n-select v-model:value="selectedId" :options="whOpts" size="small" style="width:160px" @update:value="onWhChange" />
          </template>
          <!-- 网格是主视图；占用清单与出入库记录放在同卡切页，
               避免在固定高度的工位页上再塞一块把操作区挤出屏幕。 -->
          <n-tabs v-model:value="leftTab" type="line" size="small">
            <n-tab-pane name="grid" tab="库位网格">
              <WarehouseGrid
                v-if="warehouse"
                :rows="warehouse.rows"
                :cols="warehouse.cols"
                :layers="warehouse.layers"
                :slots="slots"
                @slot-click="onSlotClick"
              />
              <n-empty v-else description="暂无仓库数据" size="small" style="margin:24px 0" />
            </n-tab-pane>

            <n-tab-pane name="occupied" tab="当前占用">
              <div class="tab-note">
                当前被占用的库位，按最后一次变动时间倒序。每格只保留最后一次变动时间，不是历史流水。
              </div>
              <n-data-table
                v-if="occupiedSlots.length"
                :columns="occupiedCols"
                :data="occupiedSlots"
                :bordered="false"
                size="small"
                :max-height="440"
              />
              <n-empty v-else description="暂无占用库位" size="small" style="margin:24px 0" />
            </n-tab-pane>

            <n-tab-pane name="movements" tab="出入库记录">
              <div class="tab-note">
                来源：边端 PLC 触发的 warehouse_in / warehouse_out 事件（不含工位手动出入库）；
                按归档策略保留约 {{ movementMeta.archive_days }} 天。
              </div>
              <n-data-table
                v-if="movements.length"
                :columns="movementCols"
                :data="movements"
                :bordered="false"
                size="small"
                :max-height="440"
              />
              <n-empty v-else-if="movementState === 'ok'" description="暂无出入库记录" size="small" style="margin:24px 0" />
              <!-- 边端插件没有这个只读接口：如实说"节点不提供"，
                   不能伪装成"暂无记录"，否则会被误读成"确实没进出过货"。 -->
              <n-empty v-else-if="movementState === 'unavailable'" description="当前节点未提供出入库记录接口" size="small" style="margin:24px 0" />
              <n-empty v-else-if="movementState === 'error'" description="出入库记录加载失败" size="small" style="margin:24px 0" />
              <n-empty v-else description="加载中…" size="small" style="margin:24px 0" />
            </n-tab-pane>
          </n-tabs>
        </n-card>
      </n-gi>
      <n-gi>
        <n-card title="统计" size="small">
          <n-descriptions :column="1" size="small">
            <n-descriptions-item label="空闲">{{ wStats.empty || 0 }}</n-descriptions-item>
            <n-descriptions-item label="占用">{{ wStats.occupied || 0 }}</n-descriptions-item>
            <n-descriptions-item label="预留">{{ wStats.reserved || 0 }}</n-descriptions-item>
            <n-descriptions-item label="占用率">{{ usage }}%</n-descriptions-item>
          </n-descriptions>
        </n-card>
        <n-card title="操作" size="small" style="margin-top:12px">
          <n-space vertical>
            <n-text depth="3" style="font-size:12px">
              {{ selected ? `已选：行${selected.row_no} 列${selected.col_no} 层${selected.layer_no}（${selected.status}）` : '先在库位图上点选一个库位' }}
            </n-text>
            <n-button size="small" type="primary" block :disabled="!canInbound"
              @click="requireAuth(() => showInbound = true)">手动入库</n-button>
            <n-button size="small" block :disabled="!canOutbound"
              @click="requireAuth(doOutbound)">手动出库</n-button>
          </n-space>
        </n-card>
        <n-card title="待入库料车" size="small" style="margin-top:12px">
          <n-data-table :columns="trolleyCols" :data="trolleys" :bordered="false" size="small" :max-height="200" />
        </n-card>
      </n-gi>
    </n-grid>

    <!-- 手动入库：先在库位图上点选目标库位，再填占用类型与对象 -->
    <n-modal v-model:show="showInbound" preset="card" title="手动入库" style="width:420px">
      <n-form label-placement="left" label-width="80">
        <n-form-item label="库位">
          <n-text>{{ slotLabel }}</n-text>
        </n-form-item>
        <n-form-item label="类型">
          <n-select v-model:value="inbound.occupant_type" :options="occupantOpts" />
        </n-form-item>
        <n-form-item label="对象编码">
          <n-input v-model:value="inbound.occupant_code" placeholder="栈板编码 / 料车号" style="width:100%" />
        </n-form-item>
        <n-form-item label="批次ID">
          <n-input-number v-model:value="inbound.lot_id" :min="1" placeholder="选填" style="width:100%" />
        </n-form-item>
      </n-form>
      <template #footer>
        <n-space justify="end">
          <n-button @click="showInbound = false">取消</n-button>
          <n-button type="primary" :loading="busy" @click="doInbound">确认入库</n-button>
        </n-space>
      </template>
    </n-modal>

    <LoginModal />
  </div>
</template>

<script setup lang="ts">
import { ref, onMounted, onUnmounted, computed } from 'vue'
import { useMessage } from 'naive-ui'
import http from '../../api/http'
import { tStatus, formatTime } from '../../utils/status'
import { useAuth } from '../../composables/useAuth'
import LoginModal from '../../components/LoginModal.vue'
import ModuleAlert from '../../components/ModuleAlert.vue'
import WarehouseGrid from '../../components/warehouse/WarehouseGrid.vue'

const message = useMessage()
const { isLoggedIn, userName, requireAuth, logout } = useAuth()
const clock = ref('')
const warehouses = ref<any[]>([])
const warehouse = ref<any>(null)
const selectedId = ref<number | null>(null)
const slots = ref<any[]>([])
const wStats = ref<Record<string, number>>({ empty: 0, occupied: 0 })
const trolleys = ref<any[]>([])
let timer: any

// --- 占用清单 / 出入库记录 ---
//
// 两个视图的数据来源不同，不能混为一谈：
//   当前占用：直接来自 /wh/:id/slots（每格只有最后一次变动时间，不是流水）；
//   出入库记录：只来自中心 edge_events 的 PLC 事件，工位手动出入库不发事件。
const leftTab = ref('grid')
const lots = ref<any[]>([])
const movements = ref<any[]>([])
const movementMeta = ref({ archive_days: 30 })
// ok=接口可用但可能为空；unavailable=该节点没有这个只读接口（边端）；
// error=请求失败（网络/500），三种情况给不同提示，避免把"取不到"说成"没有"。
const movementState = ref<'loading' | 'ok' | 'unavailable' | 'error'>('loading')
// 边端已知没有该接口时不再每 20 秒重复 404，切仓库时允许重新探测。
const movementsUnavailable = ref(false)

const occupantMap: Record<string, string> = { pallet: '栈板', trolley: '料车' }
const directionMap: Record<string, string> = { in: '入库', out: '出库' }
const movementStatusMap: Record<string, string> = {
  received: '待处理', processed: '已处理', failed: '失败', skipped: '已跳过',
}

function occupantLabel(t?: string) {
  return t ? (occupantMap[t] || t) : '—'
}

// lot_id 是中心内部 id，现场认的是批号：能翻成 code 就翻，翻不到退回 #id，
// 不猜、不留空。
function lotLabel(id?: number | null) {
  if (!id) return '—'
  const lot = lots.value.find(l => l.id === id)
  return lot?.code || `#${id}`
}

const occupiedSlots = computed(() =>
  slots.value
    .filter(s => s.status === 'occupied')
    .slice()
    .sort((a, b) => new Date(b.updated_at || 0).getTime() - new Date(a.updated_at || 0).getTime())
)

const occupiedCols = [
  { title: '位置', key: 'pos', width: 90, render: (r: any) => `${r.row_no}-${r.col_no}-${r.layer_no}` },
  { title: '类型', key: 'occupant_type', width: 70, render: (r: any) => occupantLabel(r.occupant_type) },
  { title: '对象', key: 'occupant_code', width: 120, render: (r: any) => r.occupant_code || (r.occupant_id ? `#${r.occupant_id}` : '—') },
  { title: '批次', key: 'lot_id', render: (r: any) => lotLabel(r.lot_id) },
  { title: '最近变动', key: 'updated_at', width: 160, render: (r: any) => formatTime(r.updated_at) },
]

const movementCols = [
  { title: '时间', key: 'occurred_at', width: 160, render: (r: any) => formatTime(r.occurred_at) },
  { title: '方向', key: 'direction', width: 60, render: (r: any) => directionMap[r.direction] || r.direction },
  { title: '库位', key: 'pos', width: 90, render: (r: any) => `${r.row}-${r.col}-${r.layer}` },
  { title: '类型', key: 'occupant_type', width: 70, render: (r: any) => occupantLabel(r.occupant_type) },
  { title: '批次', key: 'lot_id', width: 120, render: (r: any) => lotLabel(r.lot_id) },
  { title: '状态', key: 'status', width: 80, render: (r: any) => movementStatusMap[r.status] || r.status },
]

async function loadLots() {
  try {
    const res: any = await http.get('/lots?page=1&page_size=100')
    // /lots 是 {items,total}；仍按全站约定兼容裸数组。
    lots.value = res.data?.items || res.data || []
  } catch {
    // 批次翻译是辅助信息：winding 模块未启用时 /lots 会 403，
    // 不能因此让仓库页整体失败；列表退回显示 #id。
    lots.value = []
  }
}

async function loadMovements(id: number, force = false) {
  if (movementsUnavailable.value && !force) return
  movementState.value = 'loading'
  try {
    const res: any = await http.get(`/warehouses/${id}/movements?limit=50`)
    const data = res.data
    const rows = data?.items || data || []
    movements.value = Array.isArray(rows) ? rows : []
    movementMeta.value = { archive_days: data?.archive_days ?? 30 }
    movementState.value = 'ok'
    movementsUnavailable.value = false
  } catch (e: any) {
    movements.value = []
    if (e?.response?.status === 404) {
      movementsUnavailable.value = true
      movementState.value = 'unavailable'
    } else {
      movementState.value = 'error'
    }
  }
}

// --- 手动入库/出库 ---
//
// 这两个按钮原来绑的是 `requireAuth(() => {})` —— 点了什么都不发生。
// 现场会以为"已经手动入库了"，实际库里没变，账面与实物直接错位。
// 现在接真实接口，并且：
//   入库只在空位/预留位可用，出库只在占用位可用（与后端校验一致）
//   未选中库位时按钮置灰，而不是点了没反应
const selected = ref<any>(null)
const showInbound = ref(false)
const busy = ref(false)
const inbound = ref<{ occupant_type: string; occupant_code: string; lot_id: number | null }>({
  occupant_type: 'pallet', occupant_code: '', lot_id: null,
})
const occupantOpts = [
  { label: '栈板', value: 'pallet' },
  { label: '料车', value: 'trolley' },
]
const slotLabel = computed(() =>
  selected.value ? `行${selected.value.row_no} 列${selected.value.col_no} 层${selected.value.layer_no}` : '')
const canInbound = computed(() =>
  !!selected.value && ['empty', 'reserved'].includes(selected.value.status))
const canOutbound = computed(() => !!selected.value && selected.value.status === 'occupied')

function onSlotClick(slot: any) {
  selected.value = slot
}

async function doInbound() {
  if (!selected.value || !warehouse.value) return
  if (!inbound.value.occupant_code) {
    message.warning('请填写对象编码')
    return
  }
  busy.value = true
  try {
    await http.post(`/warehouses/${warehouse.value.id}/inbound`, {
      row: selected.value.row_no,
      col: selected.value.col_no,
      layer: selected.value.layer_no,
      occupant_type: inbound.value.occupant_type,
      occupant_code: inbound.value.occupant_code,
      lot_id: inbound.value.lot_id || undefined,
    })
    message.success('已入库')
    showInbound.value = false
    inbound.value.occupant_code = ''
    inbound.value.lot_id = null
    selected.value = null
    await loadSlots(warehouse.value.id)
  } catch (e: any) {
    // 后端会区分 404 库位不存在 / 409 库位不可用，原样展示：
    // 笼统的"操作失败"会让现场反复重试同一个错误。
    message.error(e?.response?.data?.message || '入库失败')
  } finally {
    busy.value = false
  }
}

async function doOutbound() {
  if (!selected.value || !warehouse.value) return
  busy.value = true
  try {
    await http.post(`/warehouses/${warehouse.value.id}/outbound`, {
      row: selected.value.row_no,
      col: selected.value.col_no,
      layer: selected.value.layer_no,
    })
    message.success('已出库')
    selected.value = null
    await loadSlots(warehouse.value.id)
  } catch (e: any) {
    message.error(e?.response?.data?.message || '出库失败')
  } finally {
    busy.value = false
  }
}

const whOpts = computed(() => warehouses.value.map(w => ({ label: w.name, value: w.id })))
const usage = computed(() => { const t = (wStats.value.empty || 0) + (wStats.value.occupied || 0) + (wStats.value.reserved || 0); return t > 0 ? Math.round(((wStats.value.occupied || 0) / t) * 100) : 0 })

const trolleyCols = [
  { title: '编号', key: 'number', width: 60 },
  { title: '状态', key: 'status', width: 80, render: (r: any) => tStatus(r.status) },
]

async function onWhChange(id: number) {
  warehouse.value = warehouses.value.find(w => w.id === id)
  await loadSlots(id)
  // 切仓库时重新探测一次：上一次在边端被判为"无接口"，换到中心后应能取到。
  if (movementsUnavailable.value) void loadMovements(id, true)
}

async function loadSlots(id: number) {
  // slots 与 stats 分开取：早期用 Promise.all 耦合，stats 单独失败会让整个
  // loadSlots 抛出，网格退回空数组 —— 页面上就变成"全部空闲"，现场会误判
  // 库区是空的。库位是主数据，统计只是汇总，二者不能互相拖垮。
  try {
    const sRes: any = await http.get(`/warehouses/${id}/slots`)
    // 后端 /warehouses/:id/slots 返回的是裸数组，不是分页对象。
    // 兼容两种形状（.items 优先，回退 data 本身），避免再次出现
    // "库位全空、只剩操作按钮"的静默空白。
    slots.value = sRes.data?.items || sRes.data || []
  } catch {
    slots.value = []
  }
  try {
    const stRes: any = await http.get(`/warehouses/${id}/stats`)
    wStats.value = stRes.data || { empty: 0, occupied: 0 }
  } catch {
    // 统计取不到时保留上一次的值，而不是写 0 —— 写 0 等于谎报"全空"。
  }
  // 流水与库位是两个独立源：流水接口失败不能拖垮网格和统计。
  void loadMovements(id)
}

async function load() {
  let whRes: any, tRes: any
  try {
    [whRes, tRes] = await Promise.all([
      http.get('/warehouses'),
      http.get('/trolleys?page=1&page_size=10'),
    ])
  } catch {
    // 任一端点失败都保留上一轮的仓库/料车数据，不清空：
    // 清空会渲染成"暂无仓库数据"，等于把网络故障说成没有仓库。
    return
  }
  trolleys.value = tRes.data?.items || []
  // /warehouses 同样是裸数组：早期按 .items 读导致仓库列表恒为空、
  // warehouse 为 null，网格整块不渲染。两种形状都兼容。
  warehouses.value = whRes.data?.items || whRes.data || []
  if (warehouses.value.length && !selectedId.value) {
    selectedId.value = warehouses.value[0].id
    warehouse.value = warehouses.value[0]
    await loadSlots(warehouses.value[0].id)
  } else if (selectedId.value) {
    await loadSlots(selectedId.value)
  }
}

onMounted(() => {
  timer = setInterval(() => { clock.value = new Date().toLocaleTimeString('zh-CN', { hour12: false }); load() }, 20000)
  clock.value = new Date().toLocaleTimeString('zh-CN', { hour12: false })
  // 批号列表很少变，进场取一次即可；失败不影响其它数据。
  void loadLots()
  load()
})
onUnmounted(() => clearInterval(timer))
</script>

<style scoped>
.station { height:100vh; background:var(--paper); padding:16px; display:flex; flex-direction:column; overflow:hidden; }
/* 现场屏幕固定在支架上，整页滚动会让操作区滑出可视范围：
   内容区撑满剩余高度，需要滚动的是网格和大表格自身。 */
.station-body { flex:1; min-height:0; }

.station-header { display:flex; justify-content:space-between; align-items:center; margin-bottom:12px; }
.nameplate { display:flex; align-items:stretch; gap:12px; background:var(--plate); border:1px solid var(--line); border-radius:2px; padding:10px 18px 10px 14px; }
.nameplate-bar { width:4px; background:var(--igh-red); }
.nameplate-text { display:flex; flex-direction:column; gap:2px; }
.nameplate h1 { margin:0; font-family:var(--font-display); font-size:22px; font-weight:600; line-height:1.15; letter-spacing:.02em; color:var(--graphite); }
.nameplate-sub { font-family:var(--font-mono); font-size:11px; letter-spacing:.08em; color:var(--steel-light); }

.header-info { display:flex; align-items:center; gap:14px; }
.clock { font-family:var(--font-mono); font-size:20px; font-variant-numeric:tabular-nums; color:var(--graphite); }
.user { font-size:12px; color:var(--ok); }

/* 卡片标题沿用全站的"细线分隔"规则 */
:deep(.n-card-header) { border-bottom:1px solid var(--line-soft); }
:deep(.n-card-header__main) { font-family:var(--font-display); font-size:15px; font-weight:600; }

/* 视图来源说明：必须比正文弱，但一直可见——数据缺口不能只写在汇报里 */
.tab-note { font-size:12px; line-height:1.6; color:var(--steel); margin-bottom:8px; }
</style>

<template>
  <div class="station">
    <header class="station-header">
      <div class="nameplate">
        <span class="nameplate-bar" aria-hidden="true"></span>
        <div class="nameplate-text">
          <h1>包装工位</h1>
          <span class="nameplate-sub">PACKAGING · 包装区域</span>
        </div>
      </div>
      <div class="header-info">
        <n-tag v-if="edgeApiUnavailable" type="default" size="large" round>
          中心节点 · 无设备状态
        </n-tag>
        <n-tag v-else :type="online ? 'success' : 'error'" size="large" round>
          {{ online ? '在线' : `离线 · 待同步 ${queueDepth} 条` }}
        </n-tag>
        <span class="clock">{{ clock }}</span>
      </div>
    </header>

    <div class="body" :class="{ dim: !online }">
      <div class="row grow">
        <!-- 垛型网格：回答"下一个装哪"，进度条只能回答"装了多少" -->
        <section class="panel grid-panel">
          <h2>
            当前栈板
            <span v-if="layout" class="layout-tag">{{ layout.code }}</span>
          </h2>

          <template v-if="layout">
            <div class="progress-line">
              已装 <span class="mono big">{{ loaded }}</span> / {{ layout.capacity }} 锭
              <span v-if="currentCell" class="cell-hint">
                · 当前 第{{ currentCell.layer }}层第{{ currentCell.position }}位
              </span>
            </div>

            <!-- 层从上层往下渲染：视觉上像在往下堆 -->
            <div class="layers">
              <div v-for="l in layout.layers.slice().reverse()" :key="l.layer" class="layer">
                <span class="layer-label">L{{ l.layer }}</span>
                <div class="cells">
                  <div
                    v-for="p in l.positions"
                    :key="p"
                    class="cell"
                    :class="cellState(l.layer, p)"
                  />
                </div>
              </div>
            </div>
          </template>

          <div v-else class="empty-hint">
            未配置垛型。<code>pallets</code> 段需要在现场配置里填写，否则无法显示装载位置。
          </div>
        </section>

        <!-- 扫码上料：打包机出垛按 current_position='packing' 回查锭明细，
             没有这个入口现场就从不调用 intake，栈板只能记锭数、不知道是哪几锭。 -->
        <section class="panel scan-panel">
          <div class="panel-head">
            <h2>扫码上料</h2>
            <span class="muted total">已扫 {{ scanList.length }} 锭</span>
          </div>
          <input
            ref="scanInput"
            v-model="scanCode"
            class="scan-input"
            placeholder="扫描丝饼标签后回车"
            autocomplete="off"
            @keyup.enter="lookupBobbin"
          />
          <div class="scan-status" :class="scanState">{{ scanMessage }}</div>
          <div class="scan-list">
            <div v-for="b in scanList" :key="b.id" class="scan-item">
              <span class="mono ellipsis" :title="b.code">{{ b.code }}</span>
              <span class="mono muted">{{ b.grade || '—' }}</span>
              <span class="muted ellipsis">{{ positionText(b.current_position) }}</span>
            </div>
            <div v-if="!scanList.length" class="empty-hint">尚未扫码</div>
          </div>
          <div class="scan-actions">
            <button class="scan-btn primary" :disabled="!scanList.length || submitting" @click="submitIntake">
              {{ submitting ? '提交中…' : '提交上料' }}
            </button>
            <button class="scan-btn" :disabled="!scanList.length || submitting" @click="clearScan">
              清空上料
            </button>
          </div>
        </section>

        <section class="panel side-panel">
          <h2>当前订单</h2>
          <template v-if="activeOrder">
            <div class="order-progress">
              <span class="mono big">{{ activeOrder.packed_quantity }}</span>
              <span class="muted"> / {{ activeOrder.target_quantity }}</span>
            </div>
            <div class="kv"><span>等级</span><span class="mono">{{ activeOrder.grade_code }}</span></div>
            <div class="kv"><span>状态</span><span>{{ statusText(activeOrder.status) }}</span></div>
          </template>
          <div v-else class="empty-hint">暂无进行中的订单</div>

          <h2 style="margin-top:16px">PLC 已装锭数</h2>
          <div class="plc-count" :class="{ warn: plcDelayed }">
            {{ plcDelayed ? 'PLC 未连接' : (plcCount ?? '—') }}
          </div>

          <button class="btn-primary" :disabled="!pallets.length" @click="openPrint">
            补打标签
          </button>
        </section>
      </div>

      <!-- 底部并排：历史打包单是"这单做完没有、上了哪垛"的交接依据，
           最近栈板保留给补打标签前的核对。两者同高，随视口收缩。 -->
      <div class="row history-row">
        <section class="panel history-panel">
          <div class="panel-head">
            <h2>历史打包单</h2>
            <span class="muted total">共 {{ histTotal }} 条</span>
            <n-select
              v-model:value="histStatus"
              :options="histStatusOpts"
              size="large"
              style="width:132px"
              @update:value="onHistStatusChange"
            />
            <!-- 翻页放在标题行：底部页码条要占掉一整行高度，工位屏上宁可多显示两行记录 -->
            <div class="pager">
              <button class="page-btn" :disabled="histPage <= 1" @click="gotoPage(histPage - 1)">上一页</button>
              <span class="page-idx mono">{{ histPage }} / {{ histPages }}</span>
              <button class="page-btn" :disabled="histPage >= histPages" @click="gotoPage(histPage + 1)">下一页</button>
            </div>
          </div>

          <div class="hist-table">
            <div class="hist-row hist-thead">
              <span>单号</span>
              <span>状态</span>
              <span>批次</span>
              <span>托盘</span>
              <span>时间</span>
              <span>操作</span>
            </div>
            <div class="hist-body">
              <div v-for="o in histOrders" :key="o.id" class="hist-row hist-item">
                <span class="cell-order">
                  <!-- 业务单号是两端对齐的唯一键；存量单没有编码时回退到本地 id -->
                  <span class="mono ellipsis" :title="o.code || `#${o.id}`">{{ o.code || `#${o.id}` }}</span>
                  <!-- 进度是真实字段 packed_quantity/target_quantity，不另设列以省横向空间 -->
                  <span class="muted progress">{{ o.packed_quantity }}/{{ o.target_quantity }}</span>
                </span>
                <span>
                  <n-tag :type="orderTagType(o.status)" size="medium">{{ statusText(o.status) }}</n-tag>
                </span>
                <span class="mono ellipsis">{{ lotLabel(o.lot_id) }}</span>
                <span class="mono ellipsis" :title="palletLabel(o.id)">{{ palletLabel(o.id) }}</span>
                <span class="muted" :title="fullTime(o)">{{ shortTime(o.created_at) }}</span>
                <span class="op-cell">
                  <!-- 中心托管页没有边端完成接口（edgeApiUnavailable 时 404），不渲染按钮 -->
                  <button
                    v-if="o.status === 'in_progress' && !edgeApiUnavailable"
                    class="btn-done"
                    :disabled="completing === o.id"
                    @click="completeOrder(o)"
                  >完成</button>
                </span>
              </div>
              <div v-if="histError" class="empty-hint err">{{ histError }}</div>
              <div v-else-if="!histOrders.length" class="empty-hint">暂无打包记录</div>
            </div>
          </div>
        </section>

        <section class="panel list-panel">
          <h2>最近栈板</h2>
          <div class="list">
            <div v-for="p in pallets" :key="p.id" class="list-item">
              <span class="mono">{{ p.code }}</span>
              <span class="mono">{{ p.grade_code || '—' }}</span>
              <span class="mono">{{ p.bobbin_count }} 锭</span>
              <span class="muted">{{ formatTime(p.created_at) }}</span>
            </div>
            <div v-if="!pallets.length" class="empty-hint">暂无栈板记录</div>
          </div>
        </section>
      </div>
    </div>

    <n-modal v-model:show="showCreateOrder" preset="card" title="新建包装订单" style="width:420px">
      <n-form label-placement="left" label-width="80">
        <n-form-item label="批次">
          <n-select v-model:value="newOrder.lot_id" :options="lotOpts" filterable placeholder="选择批次" />
        </n-form-item>
        <n-form-item label="等级">
          <n-input v-model:value="newOrder.grade_code" placeholder="A / AA / B" />
        </n-form-item>
        <n-form-item label="目标数量">
          <n-input-number v-model:value="newOrder.target_quantity" :min="1" style="width:100%" />
        </n-form-item>
      </n-form>
      <template #footer>
        <n-space justify="end">
          <n-button @click="showCreateOrder = false">取消</n-button>
          <n-button type="primary" :loading="creating" @click="doCreateOrder">创建</n-button>
        </n-space>
      </template>
    </n-modal>

    <LoginModal />
    <PrintLabelModal v-model:show="showPrint" :preset="printPreset" />
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted } from 'vue'
import http from '../../api/http'
import { tStatus, formatTime } from '../../utils/status'
import { isEdgeRuntime } from '../../utils/edge'
import { useAuth } from '../../composables/useAuth'
import { useMessage } from 'naive-ui'
import LoginModal from '../../components/LoginModal.vue'
import PrintLabelModal from '../../components/PrintLabelModal.vue'

const { requireAuth } = useAuth()
const message = useMessage()

const clock = ref('')
const online = ref(true)
const queueDepth = ref(0)
const orders = ref<any[]>([])
const pallets = ref<any[]>([])
const lots = ref<any[]>([])
const showPrint = ref(false)
const printPreset = ref<any>({})

// --- 扫码上料 ---
// 扫码枪给的是标签编码，intake 只收自增 id，所以先调 by-code 换 id。
type PendingBobbin = { id: number; code: string; grade: string; current_position: string }
const scanInput = ref<HTMLInputElement>()
const scanCode = ref('')
const scanList = ref<PendingBobbin[]>([])
const scanState = ref<'idle' | 'ok' | 'bad'>('idle')
const scanMessage = ref('等待扫码')
const scanning = ref(false)
const submitting = ref(false)

function positionText(p?: string) {
  if (p === 'packing') return '在包装工位'
  if (p === 'pallet') return '已上垛'
  if (p === 'warehouse') return '仓库'
  return p || '—'
}

function focusScan() {
  scanInput.value?.focus()
}

// lookupBobbin 扫码后把编码换成待上料条目。
// 404 是现场常态（扫错、贴错、别的产线的锭），单独给明确措辞。
async function lookupBobbin() {
  const code = scanCode.value.trim()
  if (!code || scanning.value) return
  scanning.value = true
  try {
    const r: any = await http.get('/bobbins/by-code', { params: { code } })
    const b = r.data
    if (!b?.id) {
      scanState.value = 'bad'
      scanMessage.value = '查无此丝饼，请确认标签'
      return
    }
    // 同一锭重复扫是常见的误触：重复加入会让上料数量虚高。
    if (scanList.value.some(x => x.id === b.id)) {
      scanState.value = 'bad'
      scanMessage.value = `${b.code} 已在待上料列表`
      return
    }
    scanList.value.push({
      id: b.id,
      code: b.code,
      grade: b.grade || '',
      current_position: b.current_position || '',
    })
    scanState.value = 'ok'
    scanMessage.value = `已加入：${b.code}`
  } catch (e: any) {
    scanState.value = 'bad'
    scanMessage.value = e?.response?.status === 404
      ? '查无此丝饼，请确认标签'
      : (e?.response?.data?.message || '查询失败')
  } finally {
    scanCode.value = ''
    scanning.value = false
    focusScan()
  }
}

// submitIntake 提交本批扫码结果。
// accepted/problems 都原样展示：被拒的锭（不存在、已上垛）要让人当场补，
// 只报"提交成功"会让缺口一直留到出垛才发现。
async function submitIntake() {
  if (!scanList.value.length || submitting.value) return
  submitting.value = true
  try {
    const r: any = await http.post('/bobbins/intake', {
      bobbin_ids: scanList.value.map(b => b.id),
    })
    const accepted = r.data?.count ?? 0
    const problems: string[] = r.data?.problems || []
    if (problems.length) {
      message.warning(`已上料 ${accepted} 锭，${problems.length} 锭未受理：${problems.join('；')}`)
      // 有未受理项时保留清单：被拒的锭（不存在、已上垛）要让人当场处理，
      // 直接清空会让人无从知道刚才扫的是哪几锭，缺口拖到出垛才发现。
    } else {
      message.success(`已上料 ${accepted} 锭`)
      // 全部受理才清空，下一盘从空表开始扫，避免旧条目被重复提交。
      scanList.value = []
    }
    scanState.value = 'idle'
    scanMessage.value = '等待扫码'
  } catch (e: any) {
    message.error(e?.response?.data?.message || '提交上料失败')
  } finally {
    submitting.value = false
    focusScan()
  }
}

// 清空上料只丢弃本地未提交的清单，不调用 intake 的 replace。
// replace=true 会连带清掉上一盘仍在包装工位等出垛的锭，误点会让打包机
// 回查落空、栈板丢明细；真要换盘清除，应由上料流程而不是这个按钮负责。
function clearScan() {
  scanList.value = []
  scanState.value = 'idle'
  scanMessage.value = '等待扫码'
  focusScan()
}

// 垛型来自现场配置（/edge/config 的 applied.pallets）。
// 不写死层数与列数：不同产品/包装机的垛型不同，且 PLC 只给得出总层数。
const layout = ref<any>(null)

// PLC 实时已装锭数：用来算"当前装到第几格"
const plcCount = ref<number | null>(null)
const plcDelayed = ref(false)

// 中心没有 /edge/config、/edge/plc/values、/edge/sync/status 这几条边端专属接口，
// 从中心托管打开本页时它们恒 404。404 表示"该节点不提供"，不是"PLC 断线"
// 或"没配置垛型"——把两者混为一谈会误导现场去查根本不存在的设备故障。
const edgeApiUnavailable = ref(false)

const creating = ref(false)
const showCreateOrder = ref(false)
const newOrder = ref<{ lot_id: number | null; grade_code: string; target_quantity: number }>({
  lot_id: null, grade_code: 'A', target_quantity: 48,
})
const lotOpts = computed(() => lots.value.map(l => ({ label: `${l.code} ${l.name || ''}`.trim(), value: l.id })))

// --- 历史打包单 ---
// 与上面用于"当前订单/新建订单"的数据分开：历史列表有独立的筛选与分页，
// 混在同一份 orders 里会让 5s 轮询把用户正在翻的页重置掉。
const HIST_PAGE_SIZE = 10
const histOrders = ref<any[]>([])
const histTotal = ref(0)
const histPage = ref(1)
const histStatus = ref<string>('')
const histError = ref('')
// 正在提交完成的订单 id：按钮防连点，避免一次点击发两条完成
const completing = ref<number | null>(null)
// 全部批次：历史单可能挂在已结束的批次上，只用 active 批次查不到编码
const allLots = ref<any[]>([])

const histStatusOpts = [
  { label: '全部状态', value: '' },
  { label: '待处理', value: 'pending' },
  { label: '进行中', value: 'in_progress' },
  { label: '已完成', value: 'completed' },
]

const histPages = computed(() => Math.max(1, Math.ceil(histTotal.value / HIST_PAGE_SIZE)))

// lotMap 合并两个来源：active 批次（新建订单用）与全量批次（历史单编码解析）。
// 边端 /lots 缺省只返回 active，查不到就显示 "批次 #id"——不猜编码。
const lotMap = computed(() => {
  const m: Record<number, string> = {}
  for (const l of [...allLots.value, ...lots.value]) m[l.id] = l.code
  return m
})

// 托盘归属只认 pallets.packing_order_id（真实关联字段），不按时间窗猜。
const palletMap = computed(() => {
  const m: Record<number, string[]> = {}
  for (const p of pallets.value) {
    if (p.packing_order_id == null) continue
    const codes = m[p.packing_order_id] || (m[p.packing_order_id] = [])
    codes.push(p.code)
  }
  return m
})

function lotLabel(id: number) { return lotMap.value[id] || `批次 #${id}` }

function palletLabel(orderId: number) {
  const codes = palletMap.value[orderId]
  if (!codes?.length) return '—'
  return codes.length > 2 ? `${codes.slice(0, 2).join('、')} +${codes.length - 2}` : codes.join('、')
}

// 状态色与顶部在线徽标同一套语义：进行中用信息蓝、已完成为成功绿、待处理为警示黄
function orderTagType(s: string): 'default' | 'info' | 'success' | 'warning' {
  if (s === 'completed') return 'success'
  if (s === 'in_progress') return 'info'
  if (s === 'pending') return 'warning'
  return 'default'
}

// 工位屏一屏只看最近的操作，完整日期放 tooltip
function shortTime(ts?: string) {
  if (!ts) return '—'
  const d = new Date(ts)
  if (Number.isNaN(d.getTime())) return '—'
  const p = (n: number) => String(n).padStart(2, '0')
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}

function fullTime(o: any) {
  const done = o.completed_at ? `完成 ${formatTime(o.completed_at)}` : ''
  return [`创建 ${formatTime(o.created_at)}`, done].filter(Boolean).join(' · ')
}

async function loadHistory() {
  // 形状兼容：/packing-orders 是 {items,total}，但仍按 items || data || [] 取值，
  // 任一端调整形状时不至于整页静默空白。
  try {
    const params: Record<string, any> = { page: histPage.value, page_size: HIST_PAGE_SIZE }
    if (histStatus.value) params.status = histStatus.value
    const r: any = await http.get('/packing-orders', { params })
    const items = r.data?.items || r.data || []
    histOrders.value = Array.isArray(items) ? items : []
    histTotal.value = r.data?.total ?? histOrders.value.length
    histError.value = ''
    // 最后一页被清空时退回有效页再取一次，否则会停在空页
    if (!histOrders.value.length && histPage.value > 1) {
      histPage.value = histPages.value
      await loadHistory()
    }
  } catch {
    // 历史读取失败只影响本面板，不把整页判成离线：
    // 这些是查询数据，在线状态由 /edge/sync/status 单独决定。
    histError.value = '历史打包单读取失败'
    histOrders.value = []
    histTotal.value = 0
  }
}

async function loadAllLots() {
  try {
    const r: any = await http.get('/lots?page=1&page_size=100')
    const items = r.data?.items || r.data || []
    allLots.value = Array.isArray(items) ? items : []
  } catch {
    // 只用于显示批次编码，失败退回 "批次 #id"
    allLots.value = []
  }
}

function onHistStatusChange() {
  histPage.value = 1
  loadHistory()
}

// completeOrder 人工结束进行中的打包单。
// 完成后边端会在业务事务内入队 complete op，联网后自动同步到中心；
// 这里只负责触发本地动作并刷新列表，不假装已同步。
async function completeOrder(o: any) {
  if (completing.value !== null) return
  completing.value = o.id
  try {
    await http.put(`/packing-orders/${o.id}/complete`)
    message.success(`订单 ${o.code || '#' + o.id} 已完成`)
    await load()
    if (histPage.value !== 1) await loadHistory()
  } catch (e: any) {
    message.error(e?.response?.data?.message || '完成失败')
  } finally {
    completing.value = null
  }
}

function gotoPage(p: number) {
  const next = Math.min(Math.max(1, p), histPages.value)
  if (next === histPage.value) return
  histPage.value = next
  loadHistory()
}

let timer: any
let plcTimer: any

const activeOrder = computed(() => orders.value.find(o => o.status === 'in_progress'))

// loaded：以 PLC 为准。PLC 读不到时退回最近一垛的记录数，
// 但界面上会明确标 PLC 未连接——冻结的数字会被误读成"没在装"。
const loaded = computed(() => {
  if (plcCount.value !== null) return plcCount.value
  return 0
})

// 把"整垛第 n 锭"换算成层/位。与后端 bobbincode 的 Locate 同一套语义：
// 每位置放 bobbins_per_position 锭，按层从下往上顺序填。
const currentCell = computed(() => {
  if (!layout.value || plcCount.value === null || plcCount.value <= 0) return null
  const per = layout.value.bobbins_per_position || 1
  const posIndex = Math.floor((plcCount.value - 1) / per) + 1
  let acc = 0
  for (const l of layout.value.layers) {
    if (posIndex <= acc + l.positions) {
      return { layer: l.layer, position: posIndex - acc }
    }
    acc += l.positions
  }
  return null
})

function cellState(layer: number, position: number) {
  if (!layout.value) return {}
  const per = layout.value.bobbins_per_position || 1
  // 该格之前已经装了多少锭
  let acc = 0
  for (const l of layout.value.layers) {
    if (l.layer === layer) { acc += position - 1; break }
    acc += l.positions
  }
  const filled = acc * per
  const cur = currentCell.value
  return {
    filled: loaded.value > filled + per - 1,
    current: !!cur && cur.layer === layer && cur.position === position,
  }
}

function statusText(s: string) { return tStatus(s) }

function openPrint() {
  requireAuth(() => {
    const last = pallets.value[0]
    if (last) {
      // 预填最近一垛，避免人工重敲栈板号敲错
      printPreset.value = {
        palletCode: last.code,
        gradeCode: last.grade_code,
        bobbinCount: last.bobbin_count,
        layers: last.layers,
        totalWeight: last.total_weight || 0,
      }
    }
    showPrint.value = true
  })
}

async function doCreateOrder() {
  if (!newOrder.value.lot_id) { message.warning('请选择批次'); return }
  creating.value = true
  try {
    await http.post('/packing-orders', {
      lot_id: newOrder.value.lot_id,
      grade_code: newOrder.value.grade_code,
      target_quantity: newOrder.value.target_quantity,
    })
    message.success('订单已创建')
    showCreateOrder.value = false
    // 新单会出现在历史列表第一页，回到首页刷新，避免用户停在旧页看不到
    histPage.value = 1
    await load()
  } catch (e: any) {
    message.error(e?.response?.data?.message || '创建失败')
  } finally {
    creating.value = false
  }
}

async function loadStatus() {
  // 中心托管页没有 /edge/sync/status：按"中心节点"处理，不轮询也不报错。
  if (!isEdgeRuntime) {
    edgeApiUnavailable.value = true
    online.value = true
    return
  }
  try {
    const r: any = await http.get('/edge/sync/status')
    online.value = r.data?.online !== false
    queueDepth.value = r.data?.queue_depth || 0
  } catch (e: any) {
    // 404 = 当前节点没有这条接口（中心），不能报"离线"。
    if (e?.response?.status === 404) {
      edgeApiUnavailable.value = true
    } else {
      online.value = false
    }
  }
}

async function loadLayout() {
  // 中心没有 /edge/config：不请求，保持默认垛型提示（不误报"未配置"）。
  if (!isEdgeRuntime) return
  try {
    const r: any = await http.get('/edge/config')
    const doc = r.data?.applied
    const pallets = doc?.pallets
    if (!pallets?.layouts?.length) { layout.value = null; return }
    const code = pallets.default || pallets.layouts[0].code
    const raw = pallets.layouts.find((l: any) => l.code === code) || pallets.layouts[0]

    // 配置里只有"每层几个位置"，容量与每层起始序号要现算。
    // 后端 BuildPalletLayout 在应用配置时也算过一次，但那是服务端结构，
    // 随 /edge/config 下发的是**配置原文**，不含推导结果。
    // 这里按同一套规则（层从下往上、每位置 bobbins_per_position 锭）复算。
    const per = raw.bobbins_per_position || 1
    const layers = (raw.layers || [])
      .slice()
      .sort((a: any, b: any) => a.layer - b.layer)
      .map((l: any) => ({ layer: l.layer, positions: l.positions }))
    const totalPositions = layers.reduce((s: number, l: any) => s + l.positions, 0)

    layout.value = {
      code: raw.code,
      bobbins_per_position: per,
      layers,
      capacity: totalPositions * per,
    }
  } catch (e: any) {
    layout.value = null
    if (e?.response?.status === 404) edgeApiUnavailable.value = true
  }
}

async function load() {
  try {
    // 栈板取 100 条：既撑起"最近栈板"，也让历史单的托盘归属映射覆盖到更多订单
    const [oRes, pRes, lRes]: any[] = await Promise.all([
      http.get('/packing-orders?page=1&page_size=20'),
      http.get('/pallets?page=1&page_size=100'),
      http.get('/lots?status=active&page=1&page_size=100'),
    ])
    orders.value = oRes.data?.items || []
    pallets.value = pRes.data?.items || []
    lots.value = lRes.data?.items || []
  } catch {
    online.value = false
  }
  // 只在第一页跟随轮询刷新；用户翻到第 2 页以后是在查旧单，
  // 轮询改页/跳行会让人点错行，故暂停自动刷新，改由筛选/翻页触发。
  if (histPage.value === 1) loadHistory()
  loadStatus()
}

async function loadPlc() {
  // 中心没有 PLC 采集：不发这条请求，也不把"没有数据"误报成"设备延迟"。
  if (!isEdgeRuntime) {
    edgeApiUnavailable.value = true
    return
  }
  try {
    const r: any = await http.get('/edge/plc/values')
    plcDelayed.value = false
    const devices = (r.data?.devices || {}) as Record<string, Record<string, any>>
    for (const values of Object.values(devices)) {
      for (const [key, v] of Object.entries(values || {})) {
        // 打包机上报的已装锭数
        if (/BobbinCount|Bobbin_Count|Palletizer.*Count/i.test(key)) {
          const n = Number(v)
          if (Number.isFinite(n) && n >= 0) { plcCount.value = n; return }
        }
      }
    }
    plcCount.value = null
  } catch (e: any) {
    // 中心没有 PLC 点表接口（404），此时不该显示"PLC 未连接"：
    // 现场会跑去查打包机接线，而问题其实是这个节点不采集 PLC。
    if (e?.response?.status === 404) {
      edgeApiUnavailable.value = true
      plcDelayed.value = false
    } else {
      plcDelayed.value = true
    }
    plcCount.value = null
  }
}

onMounted(() => {
  const tick = () => { clock.value = new Date().toLocaleTimeString('zh-CN', { hour12: false }) }
  tick()
  load()
  loadLayout()
  loadPlc()
  loadAllLots()
  // 工位开机即待扫码：不自动聚焦的话，操作工得先点一下输入框才能扫。
  focusScan()
  timer = setInterval(() => { tick(); load() }, 5000)
  plcTimer = setInterval(loadPlc, 1000)
})
onUnmounted(() => { clearInterval(timer); clearInterval(plcTimer) })
</script>

<style scoped>
.station { height:100vh; background:var(--paper); padding:16px; display:flex; flex-direction:column; overflow:hidden; }
.station-header { display:flex; justify-content:space-between; align-items:center; margin-bottom:12px; flex-shrink:0; }
.nameplate { display:flex; align-items:stretch; gap:12px; background:var(--plate); border:1px solid var(--line); border-radius:2px; padding:10px 18px 10px 14px; }
.nameplate-bar { width:4px; background:var(--igh-red); }
.nameplate-text { display:flex; flex-direction:column; gap:2px; }
.nameplate h1 { margin:0; font-family:var(--font-display); font-size:22px; font-weight:600; line-height:1.15; letter-spacing:.02em; color:var(--graphite); }
.nameplate-sub { font-family:var(--font-mono); font-size:11px; letter-spacing:.08em; color:var(--steel-light); }
.header-info { display:flex; align-items:center; gap:16px; }
.clock { font-family:var(--font-mono); font-size:22px; font-variant-numeric:tabular-nums; color:var(--graphite); }

.body { flex:1; display:flex; flex-direction:column; gap:12px; min-height:0; transition:filter .2s; }
.body.dim { filter:grayscale(.8); }

.row { display:flex; gap:12px; }
.row.grow { flex:1; min-height:0; }

.panel { background:var(--plate); border:1px solid var(--line); border-radius:2px; padding:16px; }
.panel h2 { margin:0 0 12px; padding-bottom:8px; border-bottom:1px solid var(--line-soft); font-size:13px; font-weight:600; letter-spacing:.04em; color:var(--steel); }
.layout-tag { margin-left:8px; font-family:var(--font-mono); font-size:12px; font-weight:400; color:var(--steel-light); }

.grid-panel { flex:1.6; display:flex; flex-direction:column; min-height:0; }
.progress-line { margin-bottom:16px; font-size:17px; color:var(--graphite); }
.cell-hint { color:var(--igh-red); font-weight:600; }
.big { font-family:var(--font-display); font-size:38px; font-weight:600; color:var(--graphite); font-variant-numeric:tabular-nums; }

.layers { flex:1; display:flex; flex-direction:column; gap:clamp(4px, 0.7vh, 10px); justify-content:center; justify-content:safe center; overflow-y:auto; }
.layer { display:flex; align-items:center; gap:12px; }
.layer-label { width:36px; font-family:var(--font-mono); font-size:13px; color:var(--steel-light); text-align:right; }
.cells { display:flex; gap:8px; flex-wrap:wrap; }

/* 格子比进度条有用：它回答"下一个装哪"。
   尺寸随视口高度收缩：768 高的工位屏也要 6 层整屏可见，不能靠滚动找层。 */
.cell {
  width:clamp(40px, 5.2vh, 64px); height:clamp(40px, 5.2vh, 64px); border-radius:2px;
  border:2px solid var(--line); background:var(--plate);
  transition:background .2s, border-color .2s, transform .2s;
}
/* 已装：石墨实心块，远距离一眼能数 */
.cell.filled { background:var(--graphite); border-color:var(--graphite); }
/* 当前位：品牌红闪烁，是"下一步动作"的唯一提示 */
.cell.current {
  background:var(--igh-red); border-color:var(--igh-red);
  animation:pulse 1.2s ease-in-out infinite;
}
@keyframes pulse {
  0%, 100% { transform:scale(1); }
  50% { transform:scale(1.08); }
}

.side-panel { flex:1; display:flex; flex-direction:column; min-height:0; }

/* 扫码上料：宽度与订单栏同列，触摸尺寸沿用本页 44px 的按钮基线 */
.scan-panel { flex:1; display:flex; flex-direction:column; min-height:0; min-width:0; }
.scan-input { height:56px; padding:0 12px; border:1px solid var(--line); border-radius:2px;
  background:var(--plate); color:var(--graphite); font-family:var(--font-mono); font-size:18px; }
.scan-input:focus { outline:none; border-color:var(--steel); }
.scan-status { padding:8px 0; font-size:15px; color:var(--steel); }
.scan-status.ok { color:var(--graphite); }
.scan-status.bad { color:var(--warn); }
.scan-list { flex:1; overflow-y:auto; min-height:0; }
.scan-item { display:flex; gap:12px; align-items:center; padding:8px; border-bottom:1px solid var(--line-soft);
  font-size:15px; color:var(--graphite); }
.scan-item > :first-child { flex:1; min-width:0; }
.scan-actions { display:flex; gap:12px; margin-top:12px; flex-shrink:0; }
.scan-btn { flex:1; height:52px; border:1px solid var(--line); border-radius:2px;
  background:var(--plate); color:var(--graphite); font-size:18px; font-weight:600; cursor:pointer; }
.scan-btn:hover:not(:disabled) { border-color:var(--steel); }
.scan-btn.primary { border-color:var(--igh-red); background:var(--igh-red); color:#fff; }
.scan-btn.primary:hover:not(:disabled) { background:var(--igh-red-hover); }
.scan-btn:disabled { color:var(--line); border-color:var(--line); background:var(--plate); cursor:not-allowed; }
.order-progress { margin-bottom:12px; }
.kv { display:flex; justify-content:space-between; padding:8px 0; border-bottom:1px solid var(--line-soft); font-size:17px; color:var(--graphite); }
.plc-count { margin-bottom:16px; font-family:var(--font-display); font-size:44px; font-weight:600; color:var(--graphite); font-variant-numeric:tabular-nums; }
.plc-count.warn { font-size:19px; color:var(--warn); }

/* 主操作：112px 高，戴手套也能稳按 */
.btn-primary {
  height:112px; width:100%; margin-top:auto; border-radius:2px; border:none; cursor:pointer;
  background:var(--igh-red); color:#fff; font-size:28px; font-weight:600;
  transition: transform .06s, background .15s;
}
.btn-primary:hover:not(:disabled) { background:var(--igh-red-hover); }
.btn-primary:active:not(:disabled) { transform:translateY(2px); background:var(--igh-red-deep); }
.btn-primary:disabled { background:var(--line); color:var(--steel-light); cursor:not-allowed; }

/* 底部并排：高度跟随视口（1366×768 工位屏约 230px，大屏最多 264px），
   上方垛型区仍能拿到主要空间 */
.history-row { flex:0 0 clamp(208px, 30vh, 264px); min-height:0; }
.history-panel { flex:1.85; display:flex; flex-direction:column; min-height:0; min-width:0; }
.list-panel { flex:1; display:flex; flex-direction:column; min-height:0; min-width:0; }
.list { flex:1; overflow-y:auto; }
.list-item { display:flex; gap:20px; align-items:center; padding:8px; border-bottom:1px solid var(--line-soft);
  font-size:16px; color:var(--graphite); }

/* 面板标题与控制同排：筛选和翻页都是列表的一部分，不应各占一行高度 */
.panel-head { display:flex; align-items:center; gap:10px; margin-bottom:8px; padding-bottom:8px; border-bottom:1px solid var(--line-soft); flex-shrink:0; }
.panel-head h2 { flex:1; margin:0; padding:0; border:none; white-space:nowrap; }
.panel-head .total { white-space:nowrap; }

.hist-table { flex:1; display:flex; flex-direction:column; min-height:0; }
/* 列宽按工位屏常见 1366/1024 两种宽度收缩；批次与托盘是可变长文本，给可省略的 fr 列 */
.hist-row { display:grid; grid-template-columns:104px 90px minmax(0,1fr) minmax(0,1.1fr) 120px 76px;
  align-items:center; gap:12px; padding:6px 8px; font-size:15px; }
.hist-thead { flex-shrink:0; border-bottom:1px solid var(--line-soft); font-size:12px; letter-spacing:.04em; color:var(--steel-light); }
.hist-body { flex:1; overflow-y:auto; min-height:0; }
.hist-item { border-bottom:1px solid var(--line-soft); color:var(--graphite); }
.cell-order { display:flex; align-items:baseline; gap:8px; min-width:0; }
.cell-order .progress { font-size:12px; font-variant-numeric:tabular-nums; }
.ellipsis { overflow:hidden; text-overflow:ellipsis; white-space:nowrap; }

/* 完成按钮按工位触摸尺寸收窄：只占一列，但高度仍够戴手套点击 */
.op-cell { display:flex; justify-content:flex-end; }
.btn-done { height:34px; min-width:60px; padding:0 12px; border:1px solid var(--igh-red); border-radius:2px;
  background:var(--plate); color:var(--igh-red); font-size:14px; font-weight:600; cursor:pointer; }
.btn-done:hover:not(:disabled) { background:var(--igh-red); color:#fff; }
.btn-done:disabled { border-color:var(--line); color:var(--line); cursor:not-allowed; }

.pager { display:flex; align-items:center; gap:8px; flex-shrink:0; }
/* 翻页按钮按触摸尺寸做（44px 高），戴手套也能稳定点击 */
.page-btn { height:44px; min-width:76px; padding:0 12px; border:1px solid var(--line); border-radius:2px;
  background:var(--plate); color:var(--graphite); font-size:15px; cursor:pointer; }
.page-btn:hover:not(:disabled) { border-color:var(--steel); }
.page-btn:disabled { color:var(--line); cursor:not-allowed; }
.page-idx { font-size:15px; color:var(--steel); white-space:nowrap; }
.empty-hint.err { color:var(--warn); }

.mono { font-family:var(--font-mono); }
.muted { color:var(--steel-light); font-size:14px; }
.empty-hint { padding:12px 0; font-size:15px; color:var(--steel-light); }
</style>

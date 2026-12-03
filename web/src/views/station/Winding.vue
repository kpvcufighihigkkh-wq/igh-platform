<template>
  <div class="station">
    <!-- 顶部常驻：网络与同步状态。断网时必须能一眼看出，且要知道数据会不会丢 -->
    <header class="station-header">
      <div class="nameplate">
        <span class="nameplate-bar" aria-hidden="true"></span>
        <div class="nameplate-text">
          <h1>卷绕工位</h1>
          <span class="nameplate-sub">WINDING · 卷绕区域</span>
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

    <!-- 离线时整块工作区降饱和：非正常状态在余光里就能感知 -->
    <div class="body" :class="{ dim: !online }">
      <div class="row">
        <section class="panel lot-panel">
          <h2>当前批次</h2>
          <template v-if="lot">
            <div class="lot-code">{{ lot.code }}</div>
            <div class="lot-meta">{{ lot.specification }} · {{ lot.product_type }}</div>
          </template>
          <div v-else class="empty-hint">暂无活跃批次</div>
        </section>

        <section class="panel stat-panel">
          <!-- 班次标题：说明"当班"指的是哪 8 小时，避免和"今日"混为一谈 -->
          <div class="shift-head">
            <span>当前班次 · {{ shift.name }} {{ shift.window }}</span>
            <span v-if="shiftState === 'truncated'" class="stat-note warn">
              落纱记录超过 {{ shiftFetched }} 条，当班统计暂不可用
            </span>
            <span v-else-if="shiftState === 'error'" class="stat-note warn">当班统计加载失败</span>
            <span v-else-if="todayState === 'error'" class="stat-note warn">今日统计加载失败</span>
            <span v-else-if="todayState === 'ok' && todayDoff === 0" class="stat-note">今日暂无落纱</span>
          </div>
          <div class="stats-row">
            <div class="stat">
              <div class="stat-value">{{ statText(todayState, todayDoff) }}</div>
              <div class="stat-label">今日落纱</div>
            </div>
            <div class="stat">
              <div class="stat-value">{{ statText(todayState, todayBobbin) }}</div>
              <div class="stat-label">今日丝饼</div>
            </div>
            <div class="stat">
              <div class="stat-value" :class="{ warn: plcDelayed }">{{ plcDelayText }}</div>
              <div class="stat-label">PLC 数据</div>
            </div>
            <div class="stat">
              <div class="stat-value">{{ statText(shiftState, shiftDoff) }}</div>
              <div class="stat-label">当班落纱</div>
            </div>
            <div class="stat">
              <div class="stat-value">{{ statText(shiftState, shiftBobbin) }}</div>
              <div class="stat-label">当班丝饼</div>
            </div>
          </div>
        </section>
      </div>

      <div class="row grow">
        <section class="panel list-panel">
          <h2>最近落纱</h2>
          <div class="list">
            <div v-for="d in doffings" :key="d.id" class="list-item" :class="{ fresh: isFresh(d) }">
              <span class="mono">{{ d.winder_name }}</span>
              <span class="mono">#{{ d.doff_no }}</span>
              <span class="mono">{{ d.bobbin_count }} 锭</span>
              <span class="muted">{{ formatTime(d.created_at) }}</span>
            </div>
            <div v-if="!doffings.length" class="empty-hint">暂无落纱记录</div>
          </div>
        </section>

        <section class="panel trolley-panel">
          <h2>料车</h2>
          <div class="rfid-hint">当前料车：{{ currentTrolley ?? '未读到' }}</div>
          <!-- 料车状态汇总：数字来自 /trolleys 的真实列表，不做任何估算 -->
          <div v-if="trolleys.length" class="trolley-sum">
            在册 {{ trolleys.length }} 车 · 非空 {{ occupiedCount }} 车
          </div>
          <!-- 料车号由 PLC 读 RFID 后给出，不允许手打：手套环境下手打必错 -->
          <button
            class="btn-primary"
            :disabled="!currentTrolley || !online || busy"
            @click="loadTrolley"
          >
            {{ busy ? '处理中…' : '装车' }}
          </button>
          <div class="trolley-list">
            <div v-for="t in trolleys" :key="t.id" class="list-item">
              <span class="mono">#{{ t.number }}</span>
              <span class="muted">{{ statusText(t.status) }}</span>
              <!-- 应载/剩余是中心读时派生的字段；边端返回恒为 0（不派生），
                   只在确有非零值时才显示，避免把"未派生"误报成"车上 0 锭" -->
              <span v-if="showDerived(t)" class="muted">
                应载 {{ t.total_bobbins }} · 剩余 {{ t.remain_bobbins }}
              </span>
              <span v-if="t.loading_time" class="muted">{{ formatTime(t.loading_time) }}</span>
            </div>
          </div>
        </section>
      </div>

      <!-- 近 7 日趋势：直接展示后端按日聚合的真实记录，没有记录就如实空态 -->
      <section class="panel trend-panel">
        <h2>
          近 7 日产量
          <span v-if="trendState === 'ok' && trend.length" class="trend-sum">
            合计 {{ trendDoff }} 落 / {{ trendBobbin }} 锭
          </span>
        </h2>
        <div v-if="trendState === 'ok' && trend.length" class="trend-list">
          <div v-for="d in trend" :key="d.date" class="trend-item">
            <span class="mono">{{ dayLabel(d.date) }}</span>
            <span class="mono">{{ d.doff_count }} 落</span>
            <span class="mono">{{ d.bobbin_count }} 锭</span>
          </div>
        </div>
        <div v-else-if="trendState === 'error'" class="empty-hint">暂无统计 · 趋势加载失败</div>
        <div v-else-if="trendState === 'ok'" class="empty-hint">暂无统计 · 后端近 7 日无落纱记录</div>
        <div v-else class="empty-hint">暂无统计 · 加载中</div>
      </section>
    </div>

    <!-- 落筒提示：不是确认按钮，只是告知"刚刚落了一筒" -->
    <transition name="toast">
      <div v-if="toast" class="toast">{{ toast }}</div>
    </transition>

    <LoginModal />
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted } from 'vue'
import http from '../../api/http'
import { formatTime, tStatus } from '../../utils/status'
import { isEdgeRuntime } from '../../utils/edge'
import LoginModal from '../../components/LoginModal.vue'

const clock = ref('')
const online = ref(true)
const queueDepth = ref(0)

// 中心没有 /edge/sync/status、/edge/plc/values 这类边端专属接口，从中心托管
// 打开本页时恒 404。404 只说明"该节点不采集设备数据"，不是设备离线，
// 需要一个独立标记把它和真正的断线区分开。
const edgeApiUnavailable = ref(false)
const lot = ref<any>(null)
const todayDoff = ref(0)
const todayBobbin = ref(0)
const shiftDoff = ref(0)
const shiftBobbin = ref(0)
const doffings = ref<any[]>([])
const trolleys = ref<any[]>([])
const busy = ref(false)
const toast = ref('')

// 统计的加载状态：loading 时显示"—"，失败/不完整时也显示"—"。
// 不用 0 表示"没取到"——0 是真实产出为零时要显示的值，两者不能混。
type StatState = 'loading' | 'ok' | 'truncated' | 'error'
const todayState = ref<StatState>('loading')
const shiftState = ref<StatState>('loading')
const trendState = ref<StatState>('loading')
const trend = ref<any[]>([])
const shiftFetched = ref(0)
// 每秒刷新，供"当前班次"跨过 08:00/16:00/00:00 时自动切换
const nowMs = ref(Date.now())

// 班次窗口与 configs/project.yaml 的 shifts 保持一致：
//   早班 08:00–15:59 / 中班 16:00–23:59 / 夜班 00:00–07:59（Asia/Shanghai）
// 后端没有向工位页暴露班次配置的接口（shifts 表只走边端同步），
// 所以这里只能本地维护；改现场班次时间时必须同步改这里，否则"当班"会错位。
const SHIFTS = [
  { name: '早班', startMin: 8 * 60, window: '08:00–15:59' },
  { name: '中班', startMin: 16 * 60, window: '16:00–23:59' },
  { name: '夜班', startMin: 0, window: '00:00–07:59' },
]
// 现场时区固定 Asia/Shanghai（无夏令时）：不依赖终端本地时区。
// 平板可能被设成 UTC 或出厂默认，按本机时区切"今日/班次"会整体错 8 小时。
const SHANGHAI_OFFSET_MS = 8 * 3600_000
// 边端 /doffings 上限 200，中心上限 100；取 200 在边端能拿全，
// 在中心会被钳到 20 —— 所以下面用 total 判断是否取全，取不全就空态，绝不拿偏小的数当"当班产量"。
const STAT_PAGE_SIZE = 200
// 当班最多翻 5 页（1000 条）。仿真实测十几秒就能产出数百条落纱，
// 单页必然取不全；但无上限翻页会让工位机每个统计周期打十几次接口。
// 超过上限时宁可显示"—"，也不显示一个少算的数。
const STAT_MAX_PAGES = 5

// 上海墙钟：在时间戳上偏移 +8h，再用 getUTC* 读取，结果就是上海的日历字段。
function shanghaiWall(ms: number) {
  return new Date(ms + SHANGHAI_OFFSET_MS)
}
function shanghaiDayStart(ms: number) {
  const w = shanghaiWall(ms)
  return Date.UTC(w.getUTCFullYear(), w.getUTCMonth(), w.getUTCDate()) - SHANGHAI_OFFSET_MS
}
function shanghaiDateStr(ms: number) {
  const w = shanghaiWall(ms)
  const m = String(w.getUTCMonth() + 1).padStart(2, '0')
  const d = String(w.getUTCDate()).padStart(2, '0')
  return `${w.getUTCFullYear()}-${m}-${d}`
}
function currentShift(ms: number) {
  const minutes = shanghaiWall(ms).getUTCHours() * 60 + shanghaiWall(ms).getUTCMinutes()
  const startMin = minutes >= 16 * 60 ? 16 * 60 : minutes >= 8 * 60 ? 8 * 60 : 0
  return { ...SHIFTS.find((s) => s.startMin === startMin)!, startMs: shanghaiDayStart(ms) + startMin * 60_000 }
}
const shift = computed(() => currentShift(nowMs.value))

function statText(state: StatState, n: number) {
  return state === 'ok' ? String(n) : '—'
}
// 后端按服务器日聚合：date 形如 "2026-11-11T00:00:00Z"（中心）或 "2026-11-11"（边端 SQLite）。
// 只取日期部分显示，不做时区换算——原值就是聚合用的那一天。
function dayLabel(d: string) {
  return (d || '').slice(5, 10)
}
function showDerived(t: any) {
  return Number(t.total_bobbins) > 0 || Number(t.remain_bobbins) > 0
}
const occupiedCount = computed(() => trolleys.value.filter((t) => t.status && t.status !== 'empty').length)
const trendDoff = computed(() => trend.value.reduce((s, d) => s + (Number(d.doff_count) || 0), 0))
const trendBobbin = computed(() => trend.value.reduce((s, d) => s + (Number(d.bobbin_count) || 0), 0))

// PLC 最近一次读到的料车 RFID。
// 值来自 /edge/plc/values，页面不生成、不修改，只展示与使用。
const currentTrolley = ref<number | null>(null)
// 真实芯片号；与车号分开保存。把车号当 RFID 上行会让中心把两辆车的身份混在一起。
const currentRFID = ref('')
const plcDelayed = ref(false)

const plcDelayText = computed(() => (plcDelayed.value ? '延迟' : '正常'))

// 已提示过的落纱 id：避免轮询每次都重复提示"新落纱"
const seenDoffIds = new Set<number>()
let firstLoadDone = false

let timer: any
let plcTimer: any
let statsTimer: any

function statusText(s: string) {
  return tStatus(s)
}

function isFresh(d: any) {
  return Date.now() - new Date(d.created_at).getTime() < 60_000
}

function showToast(msg: string) {
  toast.value = msg
  setTimeout(() => { if (toast.value === msg) toast.value = '' }, 4000)
}

// 检测到新落纱时提示。
//
// 不做"确认"按钮：PLC 已经自动写库了，每筒弹一次确认，
// 一个班要点上千次，工人只会盲目连点，反而更容易错过真正需要留意的异常。
function notifyNewDoffings(list: any[]) {
  const fresh = list.filter((d) => !seenDoffIds.has(d.id))
  fresh.forEach((d) => seenDoffIds.add(d.id))
  // 首次加载只是把历史读出来，不提示
  if (!firstLoadDone) { firstLoadDone = true; return }
  if (fresh.length) {
    const latest = fresh[0]
    showToast(`新落纱：${latest.winder_name} #${latest.doff_no}（${latest.bobbin_count} 锭）`)
  }
}

async function loadStatus() {
  // 中心托管页没有 /edge/sync/status：直接按"中心节点"处理，
  // 不轮询、不发请求——否则每 2 秒刷一条 404，控制台完全没法看。
  if (!isEdgeRuntime) {
    edgeApiUnavailable.value = true
    online.value = true
    return
  }
  try {
    const r: any = await http.get('/edge/sync/status')
    online.value = r.data?.online !== false
    queueDepth.value = r.data?.queue_depth || 0
    edgeApiUnavailable.value = false
  } catch (e: any) {
    // 404 = 中心没有这条边端专属接口，不能报"离线"误导现场去查网络。
    if (e?.response?.status === 404) {
      edgeApiUnavailable.value = true
    } else {
      online.value = false
    }
  }
}

async function load() {
  try {
    const [lotRes, doffRes, trolleyRes]: any[] = await Promise.all([
      http.get('/lots?status=active&page=1&page_size=1'),
      http.get('/doffings?page=1&page_size=10'),
      http.get('/trolleys?page=1&page_size=10'),
    ])
    lot.value = (lotRes.data?.items || lotRes.data || [])[0] || null
    const ds = doffRes.data?.items || doffRes.data || []
    notifyNewDoffings(ds)
    doffings.value = ds
    trolleys.value = trolleyRes.data?.items || trolleyRes.data || []
  } catch {
    online.value = false
  }
  loadStatus()
}

// 今日统计：/stats/daily-output 是服务端聚合，天然完整。
// days=1 的窗口是"最近 24 小时"，跨零点时数组里可能同时有昨天和今天两行，
// 因此按日期精确匹配今天，取不到就是今天真的没有落纱（0），不拿昨天的数顶替。
//
// 已知口径限制：后端按 UTC 日分桶（date 是 UTC 零点），
// 本地 00:00–07:59 的落纱会落在前一个 UTC 日期桶里，不会被算进"今日"。
// 没有可比对的真实数据源，这里不补数，如实按后端口径显示。
async function loadToday() {
  try {
    const r: any = await http.get('/stats/daily-output?days=1')
    // 裸数组：?.items 只是防御性兼容，避免后端改形状后页面静默空白
    const rows = r.data?.items || r.data || []
    const todayStr = shanghaiDateStr(Date.now())
    const row = Array.isArray(rows) ? rows.find((d: any) => (d.date || '').slice(0, 10) === todayStr) : null
    todayDoff.value = row ? Number(row.doff_count) || 0 : 0
    todayBobbin.value = row ? Number(row.bobbin_count) || 0 : 0
    todayState.value = 'ok'
  } catch {
    todayState.value = 'error'
  }
}

// 当班统计：后端没有按班次聚合的接口（doffings.shift_id 目前全为 NULL），
// 只能取落纱记录，按 created_at 落在当前班次窗口内求和。
//
// 完整性判断：接口返回的 total 大于已取条数，说明还有更早的记录没取到，
// 此时绝不把已取部分的和当作"当班产量"——显示"—"并说明取不全。
// 列表按 id 倒序，落纱又是按时间顺序入库的，所以翻到一条早于班次起点即可停。
async function loadShift() {
  try {
    const start = currentShift(Date.now()).startMs
    const items: any[] = []
    let covered = false
    for (let page = 1; page <= STAT_MAX_PAGES; page++) {
      const r: any = await http.get(`/doffings?page=${page}&page_size=${STAT_PAGE_SIZE}`)
      // {items,total}；?.items 只是防御性兼容，避免后端改形状后页面静默空白
      const batch = r.data?.items || r.data || []
      if (!Array.isArray(batch)) break
      // 只有 {items,total} 才能证明取全；裸数组且满一页时无从得知还有多少，
      // 按"取不全"处理，绝不猜。
      const hasTotal = !!r.data && !Array.isArray(r.data) && r.data.total != null
      items.push(...batch)
      if (!batch.length) { covered = true; break }
      if (hasTotal) {
        if (items.length >= Number(r.data.total)) { covered = true; break }
      } else if (batch.length < STAT_PAGE_SIZE) {
        covered = true
        break
      } else {
        break
      }
      const oldest = new Date(batch[batch.length - 1]?.created_at).getTime()
      if (Number.isFinite(oldest) && oldest < start) { covered = true; break }
    }
    shiftFetched.value = items.length
    if (!covered) {
      shiftState.value = 'truncated'
      return
    }
    let doffs = 0
    let bobbins = 0
    for (const d of items) {
      const ts = new Date(d.created_at).getTime()
      if (!Number.isFinite(ts) || ts < start) continue
      doffs++
      bobbins += Number(d.bobbin_count) || 0
    }
    shiftDoff.value = doffs
    shiftBobbin.value = bobbins
    shiftState.value = 'ok'
  } catch {
    shiftState.value = 'error'
  }
}

// 近 7 日趋势：直接采用后端按日聚合的结果，不补零、不插值。
// 今天没有落纱时就是空数组——这是事实，不是加载失败，空态里要说明。
async function loadTrend() {
  try {
    const r: any = await http.get('/stats/daily-output?days=7')
    const rows = r.data?.items || r.data || []
    trend.value = Array.isArray(rows) ? rows : []
    trendState.value = 'ok'
  } catch {
    trend.value = []
    trendState.value = 'error'
  }
}

// 料车 RFID 来自 PLC：页面只读，不提供手输入口。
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
    let number: number | null = null
    let rfid = ''
    let rfidNumeric: number | null = null
    for (const values of Object.values(devices)) {
      for (const [key, v] of Object.entries(values || {})) {
        // 点表字段命名不固定，但 RFID 与车号必须分开取：
        // 把车号写进 rfid 会让中心把"卡号"当成另一辆车。
        if (/RF_?ID/i.test(key)) {
          rfid = String(v ?? '').trim()
          const n = Number(v)
          if (Number.isFinite(n) && n > 0) rfidNumeric = n
          continue
        }
        if (/Trolley|Car_?No/i.test(key)) {
          const n = Number(v)
          if (Number.isFinite(n) && n > 0 && number === null) number = n
        }
      }
    }
    // 点表只有 RFID 点位、没有单独车号点位时，沿用旧行为把数值当车号，
    // 但不把它同时写成 RFID——那正是之前车号混进芯片号的来源。
    if (number === null && rfidNumeric !== null) {
      number = rfidNumeric
      rfid = ''
    }
    currentTrolley.value = number
    currentRFID.value = rfid
  } catch (e: any) {
    // 读不到 PLC 时明确显示"延迟"，而不是继续显示上一次的值——
    // 冻结的数字比错误提示更容易被误认为"机器停了"。
    // 但 404 是"该节点没有 PLC 点表"（中心），不是设备延迟。
    if (e?.response?.status === 404) {
      edgeApiUnavailable.value = true
      plcDelayed.value = false
    } else {
      plcDelayed.value = true
    }
    currentTrolley.value = null
    currentRFID.value = ''
  }
}

async function loadTrolley() {
  if (!currentTrolley.value || !lot.value) return
  busy.value = true
  try {
    // 只提交当前批次的落筒：页面列表是最近若干条，跨批次整批提交会把
    // 别的批次的锭记到本车上，应载数与追溯都会错。
    const lotDoffings = doffings.value.filter((d) => !lot.value || Number(d.lot_id) === Number(lot.value.id))
    await http.post('/trolleys/load', {
      number: currentTrolley.value,
      rfid: currentRFID.value,
      lot_id: lot.value.id,
      doffing_ids: lotDoffings.map((d) => d.id).join(','),
    })
    showToast(`料车 #${currentTrolley.value} 已装车`)
    await load()
  } catch (e: any) {
    showToast(e?.response?.data?.message || '装车失败')
  } finally {
    busy.value = false
  }
}

onMounted(() => {
  const tick = () => {
    const now = new Date()
    nowMs.value = now.getTime()
    clock.value = now.toLocaleTimeString('zh-CN', { hour12: false })
  }
  tick()
  load()
  loadToday()
  loadShift()
  loadTrend()
  loadPlc()
  // 业务数据 2s：本机触摸屏轮询本地接口，开销可接受
  timer = setInterval(() => { tick(); load() }, 2000)
  // 统计 30s：一次要取整页落纱做当班求和，没必要跟着 2s 刷；
  // 工人关心的是"这一班做了多少"，半分钟延迟不影响判断
  statsTimer = setInterval(() => { loadToday(); loadShift(); loadTrend() }, 30000)
  // PLC 值 1s：称重与 RFID 需要更跟手
  plcTimer = setInterval(loadPlc, 1000)
})
onUnmounted(() => { clearInterval(timer); clearInterval(plcTimer); clearInterval(statsTimer) })
</script>

<style scoped>
.station { height:100vh; background:var(--paper); padding:16px; display:flex; flex-direction:column; overflow:hidden; }
.station-header { display:flex; justify-content:space-between; align-items:center; margin-bottom:12px; flex-shrink:0; }

/* 机台铭牌：白底 + 左侧红色刻线，与登录页、管理端同一套品牌语言 */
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

.lot-panel { flex:1; }
.lot-code { font-family:var(--font-mono); font-size:34px; font-weight:700; color:var(--graphite); }
.lot-meta { margin-top:6px; font-size:15px; color:var(--steel); }

/* 统计面板分两行：上排班次说明，下排计数。
   班次说明必须常驻——"当班"和"今日"是两个不同窗口，不标出来工人会看混 */
.stat-panel { display:flex; flex-direction:column; gap:10px; justify-content:center; }
.shift-head { display:flex; align-items:baseline; gap:12px; flex-wrap:wrap;
  font-family:var(--font-mono); font-size:12px; letter-spacing:.04em; color:var(--steel-light); }
.stat-note { font-size:13px; font-family:var(--font-body); }
.stat-note.warn { color:var(--warn); }
.stats-row { display:flex; gap:24px; align-items:center; }
.stat { text-align:center; min-width:88px; }
.stat-value { font-family:var(--font-display); font-size:40px; font-weight:600; line-height:1.1; font-variant-numeric:tabular-nums; color:var(--graphite); }
.stat-value.warn { font-size:26px; color:var(--warn); }
.stat-label { margin-top:4px; font-size:13px; color:var(--steel); }

.list-panel { flex:1.6; display:flex; flex-direction:column; min-height:0; }
.list { flex:1; overflow-y:auto; }
.list-item { display:flex; gap:16px; align-items:center; padding:10px 8px; border-bottom:1px solid var(--line-soft);
  font-size:17px; color:var(--graphite); transition:background .3s; }
/* 新落纱：浅红染 + 左侧红线，和告警同色系但更轻，不打断阅读 */
.list-item.fresh { background:var(--igh-red-tint); box-shadow:inset 3px 0 0 var(--igh-red); }
.mono { font-family:var(--font-mono); }
.muted { color:var(--steel-light); font-size:14px; }

.trolley-panel { flex:1; display:flex; flex-direction:column; min-height:0; }
.rfid-hint { margin-bottom:6px; font-family:var(--font-mono); font-size:19px; color:var(--graphite); }
.trolley-sum { margin-bottom:12px; font-size:13px; color:var(--steel-light); }
.trolley-list { flex:1; overflow-y:auto; margin-top:12px; }

/* 近 7 日：固定高度横条，不抢列表的空间；没有数据时只留一行空态 */
.trend-panel { flex-shrink:0; padding:12px 16px; }
.trend-panel h2 { display:flex; align-items:baseline; justify-content:space-between;
  margin-bottom:8px; padding-bottom:6px; }
.trend-sum { font-family:var(--font-mono); font-size:12px; font-weight:400; color:var(--steel-light); }
.trend-list { display:flex; gap:8px; flex-wrap:wrap; }
.trend-item { display:flex; gap:10px; padding:6px 10px; border:1px solid var(--line-soft);
  background:var(--paper); font-size:14px; color:var(--graphite); font-variant-numeric:tabular-nums; }
.trend-item .mono:first-child { color:var(--steel); }

/* 主操作：112px 高，戴手套也能稳按；红色只出现在可执行的主操作上 */
.btn-primary {
  height:112px; width:100%; border:none; border-radius:2px; cursor:pointer;
  background:var(--igh-red); color:#fff; font-size:28px; font-weight:600;
  transition: transform .06s, background .15s;
}
.btn-primary:hover:not(:disabled) { background:var(--igh-red-hover); }
.btn-primary:active:not(:disabled) { transform:translateY(2px); background:var(--igh-red-deep); }
.btn-primary:disabled { background:var(--line); color:var(--steel-light); cursor:not-allowed; }

.toast {
  position:fixed; left:50%; top:84px; transform:translateX(-50%);
  background:var(--graphite); color:#fff; padding:14px 26px 14px 22px;
  border-left:4px solid var(--igh-red); border-radius:2px;
  font-size:21px; box-shadow:0 6px 18px rgba(37,40,43,.28); z-index:100;
}
.toast-enter-active, .toast-leave-active { transition:opacity .2s, transform .2s; }
.toast-enter-from, .toast-leave-to { opacity:0; transform:translate(-50%, -12px); }

.empty-hint { padding:12px 0; font-size:15px; color:var(--steel-light); }
</style>

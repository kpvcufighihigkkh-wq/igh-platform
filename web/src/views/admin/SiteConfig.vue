<template>
  <div class="site-config">
    <!-- 左：边端节点 -->
    <div class="node-list">
      <div class="list-title">边端节点</div>
      <div v-for="n in nodes" :key="n.code" class="node-item"
           :class="{ active: selected?.code === n.code }" @click="selectNode(n)">
        <div class="node-name">{{ n.name || n.code }}</div>
        <div class="node-meta">
          <span>{{ n.code }}</span>
          <n-tag size="tiny" :type="n.status === 'online' ? 'success' : 'default'" :bordered="false">
            {{ n.status === 'online' ? '在线' : '离线' }}
          </n-tag>
        </div>
      </div>
      <n-empty v-if="!nodes.length" description="暂无边端节点" size="small" style="margin-top:32px" />
    </div>

    <!-- 右：配置编辑 -->
    <div class="editor" v-if="selected">
      <n-card size="small">
        <template #header>
          <n-space justify="space-between" align="center" style="width:100%">
            <span>
              现场配置 · {{ selected.name || selected.code }}
              <n-tag v-if="doc.version" size="small" :bordered="false" style="margin-left:8px">
                中心版本 {{ doc.version }}
              </n-tag>
              <!-- 边端上报的是"已生效"版本：中心版本更大时说明已下发但还没点应用 -->
              <n-tag v-if="selected.config_version" size="small" type="success" :bordered="false"
                     style="margin-left:8px">
                边端已生效 v{{ selected.config_version }}
              </n-tag>
              <n-tag v-else size="small" :bordered="false" style="margin-left:8px">
                边端未上报生效版本
              </n-tag>
            </span>
            <n-space :size="8">
              <n-button size="small" @click="openTemplates">从模板导入</n-button>
              <n-button size="small" @click="openSaveTpl">存为模板</n-button>
              <n-button size="small" @click="validateOnly" :loading="validating">仅校验</n-button>
              <n-button size="small" type="primary" @click="save" :loading="saving">保存并下发</n-button>
            </n-space>
          </n-space>
        </template>

        <n-alert v-if="problems.length" type="error" title="配置校验未通过" style="margin-bottom:12px">
          <ul class="problems">
            <li v-for="(p, i) in problems" :key="i">{{ p }}</li>
          </ul>
        </n-alert>
        <n-alert v-else-if="okTip" type="success" :bordered="false" style="margin-bottom:12px">
          {{ okTip }}
        </n-alert>

        <n-alert type="info" :bordered="false" style="margin-bottom:12px">
          保存后配置会随心跳下发到边端，但<b>不会自动生效</b>：需现场人员在边端页面确认应用。
          产线运行中切换点表会改变读取地址，必须人工确认。
        </n-alert>

        <!-- 边端已生效版本落后于中心版本：说明已下发但还没点应用 -->
        <n-alert v-if="appliedBehind" type="warning" :bordered="false" style="margin-bottom:12px">
          边端当前生效 v{{ appliedVersion }}，中心最新 v{{ doc.version }}：
          需在边端页面点「应用配置」后才会切换点表。
        </n-alert>

        <n-form-item label="修改说明" label-placement="left" label-width="76">
          <n-input v-model:value="doc.remark" placeholder="例如：07 线新增 3 号机位 / 修正装载表第 5 行" />
        </n-form-item>

        <n-tabs type="line" v-model:value="tab">
          <!-- ============ PLC 点表 ============ -->
          <n-tab-pane name="plc" :tab="`PLC 点表 (${doc.plc?.length || 0})`">
            <n-space style="margin-bottom:12px">
              <n-button size="small" @click="addDevice">添加设备</n-button>
            </n-space>

            <div class="device-list">
              <div v-for="(d, di) in doc.plc" :key="di" class="device-card">
                <div class="device-head">
                  <span class="device-code">{{ d.code || '(未命名)' }}</span>
                  <span class="device-host">{{ d.host }}:{{ d.port }} · DB{{ d.poll_groups?.[0]?.db ?? '-' }}</span>
                  <n-space :size="4">
                    <n-button text type="info" size="small" @click="openPoints(di)">编辑点表</n-button>
                    <n-button text type="error" size="small" @click="doc.plc.splice(di, 1)">删除</n-button>
                  </n-space>
                </div>
                <n-grid :cols="6" :x-gap="10" style="margin-top:10px">
                  <n-gi><n-form-item label="编号" size="small" :show-label="true">
                    <n-input v-model:value="d.code" size="small" /></n-form-item></n-gi>
                  <n-gi><n-form-item label="IP" size="small" :show-label="true">
                    <n-input v-model:value="d.host" size="small" /></n-form-item></n-gi>
                  <n-gi><n-form-item label="端口" size="small" :show-label="true">
                    <n-input-number v-model:value="d.port" size="small" :min="1" style="width:100%" /></n-form-item></n-gi>
                  <n-gi><n-form-item label="Rack" size="small" :show-label="true">
                    <n-input-number v-model:value="d.rack" size="small" :min="0" style="width:100%" /></n-form-item></n-gi>
                  <n-gi><n-form-item label="Slot" size="small" :show-label="true">
                    <n-input-number v-model:value="d.slot" size="small" :min="0" style="width:100%" /></n-form-item></n-gi>
                  <n-gi><n-form-item label="型号" size="small" :show-label="true">
                    <n-input v-model:value="d.model" size="small" /></n-form-item></n-gi>
                </n-grid>
              </div>
              <n-empty v-if="!doc.plc?.length" description="尚未配置 PLC 点表" size="small" style="margin:24px 0" />
            </div>
          </n-tab-pane>

          <!-- ============ 告警规则 ============ -->
          <n-tab-pane name="alarms" :tab="`告警规则 (${doc.alarms?.length || 0})`">
            <n-alert type="info" :bordered="false" style="margin-bottom:12px">
              规则指向点表字段：边端读到该字段由正常变异常（bool 为 true、数值非 0）时上报一条告警，
              恢复为正常时自动消除。点位从点表字段中选择，保存时后端会再核对一次。
            </n-alert>
            <n-space style="margin-bottom:12px">
              <n-button size="small" @click="addAlarm">添加规则</n-button>
              <span class="hint">同一设备内告警编码不能重复：中心靠「设备 + 编码」关联告警与恢复。</span>
            </n-space>
            <n-data-table :columns="ruleCols" :data="doc.alarms || []" size="small" :bordered="false" max-height="420" />
            <n-empty v-if="!doc.alarms?.length" description="尚未配置告警规则" size="small" style="margin:24px 0" />
          </n-tab-pane>

          <!-- ============ 装载位置查表 ============ -->
          <n-tab-pane name="loading" tab="装载位置查表">
            <n-space align="center" style="margin-bottom:12px">
              <span class="hint">容器容量</span>
              <n-input-number v-model:value="doc.loading.capacity" size="small" :min="1" style="width:110px" />
              <n-button size="small" @click="addPattern">添加模式</n-button>
              <span class="hint">
                语义：卷绕机锭位 + 落筒侧(A/B) → 容器位置。每个模式的 A、B 两列合起来必须是 1..容量 的完整排列。
              </span>
            </n-space>

            <n-collapse v-if="doc.loading?.patterns?.length">
              <n-collapse-item v-for="(p, pi) in doc.loading.patterns" :key="pi"
                               :name="String(pi)" :title="p.code || `模式 ${pi + 1}`">
                <template #header-extra>
                  <n-space :size="4">
                    <n-tag size="tiny" :bordered="false">{{ p.map?.length || 0 }} 行</n-tag>
                    <n-button text type="error" size="small" @click.stop="doc.loading.patterns.splice(pi, 1)">删除</n-button>
                  </n-space>
                </template>
                <n-space align="center" style="margin-bottom:8px">
                  <span class="hint">模式代码</span>
                  <n-input v-model:value="p.code" size="small" style="width:120px" placeholder="dx/dxw/sx/sxw/fdy" />
                  <n-button size="small" @click="addLoadingRow(p)">添加行</n-button>
                </n-space>
                <n-data-table :columns="loadingCols" :data="p.map || []" size="small" :bordered="false" max-height="360" />
              </n-collapse-item>
            </n-collapse>
            <n-empty v-else description="尚未配置装载位置查表" size="small" style="margin:24px 0" />
          </n-tab-pane>

          <!-- ============ 外检锭位映射 ============ -->
          <n-tab-pane name="heads" tab="外检锭位映射">
            <n-space style="margin-bottom:12px">
              <n-button size="small" @click="addHeadMap">添加头数配置</n-button>
              <span class="hint">语义：打标头 + 段序 → 模块内锭位；position 必须是 1..容量 的完整排列。</span>
            </n-space>

            <div v-for="(m, mi) in doc.heads.head_maps" :key="mi" class="device-card">
              <div class="device-head">
                <n-space align="center" :size="8">
                  <span class="hint">头数</span>
                  <n-input-number v-model:value="m.head_count" size="small" :min="1" style="width:90px" />
                  <span class="hint">每头段数</span>
                  <n-input-number v-model:value="m.steps_per_head" size="small" :min="1" style="width:90px" />
                  <span class="hint">容量</span>
                  <n-input-number v-model:value="m.capacity" size="small" :min="1" style="width:90px" />
                </n-space>
                <n-space :size="4">
                  <n-button text size="small" @click="fillHeadMap(m)">按头数生成空表</n-button>
                  <n-button text type="error" size="small" @click="doc.heads.head_maps.splice(mi, 1)">删除</n-button>
                </n-space>
              </div>
              <n-data-table :columns="headCols" :data="m.entries || []" size="small" :bordered="false" max-height="320" style="margin-top:8px" />
            </div>
            <n-empty v-if="!doc.heads?.head_maps?.length" description="尚未配置外检锭位映射" size="small" style="margin:24px 0" />
          </n-tab-pane>
        </n-tabs>
      </n-card>
    </div>
    <div class="editor" v-else>
      <n-empty description="请选择左侧边端节点" style="margin-top:120px" />
    </div>

    <!-- 点表编辑抽屉 -->
    <n-drawer v-model:show="showPoints" :width="880" placement="right">
      <n-drawer-content :title="`点表 · ${editDevice?.code || ''}`" closable>
        <template #header>
          <n-space align="center">
            <span>点表 · {{ editDevice?.code }}</span>
            <n-button size="tiny" @click="addPollGroup">添加分组</n-button>
          </n-space>
        </template>

        <!-- 双胞胎布局只读：偏移写错会把左右两侧数据读串，必须走完整导入流程 -->
        <n-alert v-if="editTwin" type="info" :bordered="false" style="margin-bottom:12px">
          <div class="twin-title">双胞胎布局（只读，不在本页修改）</div>
          <n-space :size="18" align="center" style="margin-top:4px">
            <span class="hint">UDT <b class="mono">{{ editTwin?.udt_size }}</b> 字节</span>
            <span class="hint">步长 <b class="mono">{{ editTwin?.stride }}</b></span>
            <span class="hint">机位 <b class="mono">{{ editTwin?.count }}</b></span>
            <span v-if="editTwin?.sides" class="hint">
              左/右偏移
              <b class="mono">{{ editTwin?.sides?.left }}</b> /
              <b class="mono">{{ editTwin?.sides?.right }}</b>
            </span>
            <n-tag v-else size="small" :bordered="false">单面锭位</n-tag>
          </n-space>
        </n-alert>
        <div v-if="editDevice" class="hint" style="margin-bottom:10px">
          该设备的 read_blocks（{{ editDevice.read_blocks?.length || 0 }} 块）与
          handshake（{{ editDevice.handshake?.length || 0 }} 步）不在本页编辑，保存时原样回传。
        </div>

        <div v-for="(g, gi) in editDevice?.poll_groups" :key="gi" class="device-card">
          <div class="device-head">
            <n-space align="center" :size="10">
              <span class="hint">分组名</span>
              <n-input v-model:value="g.name" size="small" style="width:130px" />
              <span class="hint">DB</span>
              <n-input-number v-model:value="g.db" size="small" :min="0" style="width:80px" />
              <span class="hint">起始</span>
              <n-input-number v-model:value="g.start" size="small" :min="0" style="width:80px" />
              <span class="hint">长度</span>
              <n-input-number v-model:value="g.length" size="small" :min="0" style="width:90px" />
            </n-space>
            <n-button text type="error" size="small" @click="editDevice.poll_groups.splice(gi, 1)">删除分组</n-button>
          </div>

          <n-grid :cols="6" :x-gap="10" style="margin-top:8px">
            <n-gi><n-form-item label="机位数" size="small">
              <n-input-number v-model:value="g.repeat.count" size="small" :min="0" style="width:100%" /></n-form-item></n-gi>
            <n-gi><n-form-item label="步长" size="small">
              <n-input-number v-model:value="g.repeat.stride" size="small" :min="0" style="width:100%" /></n-form-item></n-gi>
            <n-gi><n-form-item label="左侧偏移" size="small">
              <n-input-number v-model:value="g.repeat.sides.left.offset" size="small" :min="0" style="width:100%" /></n-form-item></n-gi>
            <n-gi><n-form-item label="右侧偏移" size="small">
              <n-input-number v-model:value="g.repeat.sides.right.offset" size="small" :min="0" style="width:100%" /></n-form-item></n-gi>
            <n-gi><n-form-item label="单面锭位" size="small">
              <n-switch v-model:value="g._single" size="small" /></n-form-item></n-gi>
            <n-gi><n-form-item label="轮询(ms)" size="small">
              <n-input-number v-model:value="g.interval_ms" size="small" :min="100" :step="100" style="width:100%" /></n-form-item></n-gi>
          </n-grid>

          <!-- 越界只提示不拦截：后端校验才是最终依据，前端提前指出可疑字段 -->
          <n-alert v-if="outOfRange(g).length" type="warning" :bordered="false" style="margin:6px 0">
            字段超出 UDT {{ editTwin?.udt_size }} 字节：
            <span class="mono">{{ outOfRange(g).map((p: any) => p.name || '(未命名)').join('、') }}</span>
            。保存后中心/边端仍会再校验，请核对偏移与类型。
          </n-alert>

          <n-space style="margin:6px 0" align="center">
            <n-button size="tiny" @click="addPoint(g)">添加字段</n-button>
            <span class="hint">
              绝对地址 = 起始 + 偏移；重复布局的第 i 个机位还需 + (i-1)×步长 + 侧别偏移。
            </span>
          </n-space>
          <n-data-table :columns="pointCols(g)" :data="g.points || []" size="small" :bordered="false" max-height="300" />
        </div>

        <template #footer>
          <n-space justify="end">
            <n-button @click="showPoints = false">关闭</n-button>
          </n-space>
        </template>
      </n-drawer-content>
    </n-drawer>

    <!-- 从模板导入：把模板内容载入编辑器，由人检查后保存下发 -->
    <n-modal v-model:show="showTplList" preset="card" title="从配置模板导入" style="width:720px">
      <n-space align="center" style="margin-bottom:12px">
        <n-select v-model:value="tplStationType" :options="stationTypeOpts" clearable placeholder="工位类型"
                  style="width:180px" @update:value="loadTemplates" />
        <n-button size="small" :loading="tplLoading" @click="loadTemplates">刷新</n-button>
        <span class="hint">导入只填充编辑器，不会直接下发；保存后仍需边端人工应用。</span>
      </n-space>
      <n-data-table :columns="tplCols" :data="templates" size="small" :bordered="false" max-height="420" />
      <n-empty v-if="!templates.length" description="尚无模板，可先在编辑器里「存为模板」" size="small" style="margin:24px 0" />
      <template #footer>
        <n-space justify="end">
          <n-button @click="showTplList = false">关闭</n-button>
        </n-space>
      </template>
    </n-modal>

    <!-- 存为模板：把当前编辑器内容（含 pallets 等本页不编辑的部分）整份保存 -->
    <n-modal v-model:show="showSaveTpl" preset="card" title="存为配置模板" style="width:520px">
      <n-form label-placement="left" label-width="90">
        <n-form-item label="模板名称">
          <n-input v-model:value="tplForm.name" placeholder="例如 九江 07 线卷绕点表" />
        </n-form-item>
        <n-form-item label="工位类型">
          <n-select v-model:value="tplForm.station_type" :options="stationTypeOpts" />
        </n-form-item>
        <n-form-item label="说明">
          <n-input v-model:value="tplForm.description" type="textarea" :rows="2" placeholder="适用机台/版本，方便下次挑选" />
        </n-form-item>
      </n-form>
      <n-alert type="info" :bordered="false" style="margin-top:8px">
        保存的是当前编辑器的内容（未保存的修改也会被收录）。模板里不含版本号，导入后由中心重新分配。
      </n-alert>
      <template #footer>
        <n-space justify="end">
          <n-button @click="showSaveTpl = false">取消</n-button>
          <n-button type="primary" :loading="tplSaving" @click="saveTpl">保存模板</n-button>
        </n-space>
      </template>
    </n-modal>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive, computed, onMounted, h } from 'vue'
import { NInput, NInputNumber, NSelect, NButton, useMessage } from 'naive-ui'
import http from '../../api/http'
import {
  buildPayload as buildSitePayload,
  expandPointKeys,
  normalizeDevice,
  normalizeLoading,
  normalizeHeads,
  pointAbsoluteOffset,
  outOfUdtPoints,
  twinSummary,
} from './siteConfigPayload'

const msg = useMessage()

const nodes = ref<any[]>([])
const selected = ref<any>(null)
const tab = ref('plc')
const saving = ref(false)
const validating = ref(false)
const problems = ref<string[]>([])
const okTip = ref('')

const showPoints = ref(false)
const editDevice = ref<any>(null)
// 原始文档用作保存时的底座：pallets 等本页不编辑的部分原样回传
const rawDoc = ref<any>(null)

// 与后端 siteconfig.Document 一一对应
const doc = reactive<any>({
  version: 0,
  remark: '',
  plc: [],
  loading: { capacity: 24, patterns: [] },
  heads: { head_maps: [] },
  alarms: [],
})

// 边端通过心跳上报的"已生效"版本。中心版本可能更大（已下发未应用），
// 两者分开展示，现场才不会把"已下发"当成"已生效"。
const appliedVersion = computed(() => String(selected.value?.config_version || ''))
const appliedBehind = computed(() =>
  !!(doc.version && appliedVersion.value && String(doc.version) !== appliedVersion.value))

onMounted(loadNodes)

async function loadNodes() {
  try {
    const res: any = await http.get('/edge-nodes')
    nodes.value = res.data || []
    if (nodes.value.length && !selected.value) selectNode(nodes.value[0])
  } catch (e: any) {
    msg.error('加载边端节点失败：' + (e?.message || e))
  }
}

async function selectNode(n: any) {
  selected.value = n
  problems.value = []
  okTip.value = ''
  try {
    const res: any = await http.get(`/edge-nodes/${n.code}/site-config`)
    const d = res.data
    rawDoc.value = d || null
    if (d) {
      doc.version = d.version || 0
      doc.remark = d.remark || ''
      doc.plc = (d.plc || []).map(normalizeDevice)
      doc.loading = normalizeLoading(d.loading)
      doc.heads = normalizeHeads(d.heads)
      // 规则对象逐个复制：编辑不能反写原始文档，否则"原样回传"只剩编辑后的值
      doc.alarms = (d.alarms || []).map((r: any) => ({ ...r }))
    } else {
      doc.version = 0
      doc.remark = ''
      doc.plc = []
      doc.loading = { capacity: 24, patterns: [] }
      doc.heads = { head_maps: [] }
      doc.alarms = []
    }
  } catch (e: any) {
    msg.error('加载现场配置失败：' + (e?.message || e))
  }
}

// ---- PLC ----
function addDevice() {
  doc.plc.push(normalizeDevice({
    code: '', model: '', host: '', port: 102, rack: 0, slot: 1, protocol: 's7',
    poll_groups: [],
  }))
}

function openPoints(di: number) {
  editDevice.value = doc.plc[di]
  showPoints.value = true
}

function addPollGroup() {
  if (!editDevice.value) return
  // 有 twin 的设备才默认双面；否则按单面写入，避免凭空把同一块读两遍
  editDevice.value.poll_groups.push({
    name: 'winder_data', interval_ms: 500, db: 0, start: 0, length: 0,
    repeat: { count: 0, stride: 0, sides: { left: { offset: 0 }, right: { offset: 0 } } },
    points: [], _single: !editDevice.value.twin, _hadRepeat: false,
  })
}

function addPoint(g: any) {
  g.points.push({ name: '', offset: 0, type: 'uint16', length: 0, direction: 'read' })
}

// twin 摘要只读展示；没有 twin 的设备为 null
const editTwin = computed(() => twinSummary(editDevice.value?.twin ?? null))

// 前端越界提示，最终仍以中心/边端后端校验为准
function outOfRange(g: any) {
  return outOfUdtPoints(g, editTwin.value?.udt_size || 0)
}

const pointCols = (g: any) => [
  {
    title: '字段名', key: 'name', width: 240,
    render: (row: any) => h(NInput, {
      value: row.name, size: 'small',
      'onUpdate:value': (v: string) => { row.name = v },
    }),
  },
  {
    title: '偏移', key: 'offset', width: 90,
    render: (row: any) => h(NInputNumber, {
      value: row.offset, size: 'small', min: 0,
      'onUpdate:value': (v: number | null) => { row.offset = v ?? 0 },
    }),
  },
  {
    title: '绝对地址', key: 'abs', width: 96,
    // 只读派生列：现场核对 PLC 地址时不必自己心算
    render: (row: any) => h('span', { class: 'mono' }, String(pointAbsoluteOffset(g, row))),
  },
  {
    title: '类型', key: 'type', width: 120,
    render: (row: any) => h(NSelect, {
      value: row.type, size: 'small',
      options: ['bool', 'uint8', 'int8', 'uint16', 'int16', 'uint32', 'int32', 'float32', 'float64', 'string']
        .map((t) => ({ label: t, value: t })),
      'onUpdate:value': (v: string) => { row.type = v },
    }),
  },
  {
    title: '方向', key: 'direction', width: 100,
    render: (row: any) => h(NSelect, {
      value: row.direction || 'read', size: 'small',
      options: [{ label: 'read', value: 'read' }, { label: 'write', value: 'write' }],
      'onUpdate:value': (v: string) => { row.direction = v },
    }),
  },
  {
    title: '字节长度', key: 'length', width: 100,
    render: (row: any) => h(NInputNumber, {
      value: row.length, size: 'small', min: 0,
      'onUpdate:value': (v: number | null) => { row.length = v ?? 0 },
    }),
  },
  {
    title: '位号', key: 'bit', width: 76,
    render: (row: any) => h(NInputNumber, {
      value: row.bit, size: 'small', min: 0,
      'onUpdate:value': (v: number | null) => { row.bit = v ?? 0 },
    }),
  },
  {
    title: '', key: 'op', width: 56,
    render: (row: any) => h(NButton, {
      size: 'tiny', text: true, type: 'error',
      onClick: () => { g.points.splice(g.points.indexOf(row), 1) },
    }, () => '删除'),
  },
]

// ---- 告警规则 ----
// 点位下拉来自点表展开结果；后端保存时会用同一套展开逻辑再核对，
// 两边对不上会直接报"点位不存在"，不会留下静默不生效的规则。
const deviceOptions = computed(() =>
  (doc.plc || []).filter((d: any) => d.code).map((d: any) => ({ label: d.code, value: d.code })),
)

function pointOptions(deviceCode: string): string[] {
  const dev = (doc.plc || []).find((d: any) => d.code === deviceCode)
  return dev ? expandPointKeys(dev) : []
}

const levelOptions = [
  { label: '紧急', value: 'urgent' },
  { label: '重要', value: 'important' },
  { label: '一般', value: 'normal' },
]

const ruleCols = [
  {
    title: '设备', key: 'device', width: 150,
    render: (row: any) => h(NSelect, {
      value: row.device, size: 'small', filterable: true, options: deviceOptions.value,
      'onUpdate:value': (v: string) => {
        row.device = v
        // 换设备后原点位通常不存在，清掉避免保存时才报错
        if (!pointOptions(v).includes(row.point)) row.point = ''
      },
    }),
  },
  {
    title: '点位', key: 'point', width: 240,
    render: (row: any) => h(NSelect, {
      value: row.point || null, size: 'small', filterable: true, clearable: true,
      options: pointOptions(row.device).map((k) => ({ label: k, value: k })),
      placeholder: row.device ? '选择点表字段' : '先选设备',
      'onUpdate:value': (v: string | null) => { row.point = v || '' },
    }),
  },
  {
    title: '告警编码', key: 'code', width: 140,
    render: (row: any) => h(NInput, {
      value: row.code, size: 'small', placeholder: '如 ALM-01',
      'onUpdate:value': (v: string) => { row.code = v },
    }),
  },
  {
    title: '级别', key: 'level', width: 100,
    render: (row: any) => h(NSelect, {
      value: row.level || 'normal', size: 'small', options: levelOptions,
      'onUpdate:value': (v: string) => { row.level = v },
    }),
  },
  {
    title: '告警文案', key: 'message',
    render: (row: any) => h(NInput, {
      value: row.message, size: 'small', placeholder: '留空用点位与取值',
      'onUpdate:value': (v: string) => { row.message = v },
    }),
  },
  {
    title: '处理建议', key: 'suggestion', width: 180,
    render: (row: any) => h(NInput, {
      value: row.suggestion, size: 'small', placeholder: '可留空',
      'onUpdate:value': (v: string) => { row.suggestion = v },
    }),
  },
  {
    title: '', key: 'op', width: 56,
    render: (row: any) => h(NButton, {
      size: 'tiny', text: true, type: 'error',
      onClick: () => { doc.alarms.splice(doc.alarms.indexOf(row), 1) },
    }, () => '删除'),
  },
]

function addAlarm() {
  doc.alarms.push({
    device: deviceOptions.value[0]?.value || '',
    point: '',
    code: '',
    level: 'normal',
    message: '',
    suggestion: '',
  })
}

// ---- 装载表 ----
const loadingCols = [
  {
    title: '锭位', key: 'spindle_place', width: 110,
    render: (row: any) => h(NInputNumber, {
      value: row.spindle_place, size: 'small', min: 1,
      'onUpdate:value': (v: number | null) => { row.spindle_place = v ?? 0 },
    }),
  },
  {
    title: 'A 侧位置', key: 'a', width: 110,
    render: (row: any) => h(NInputNumber, {
      value: row.a, size: 'small', min: 1,
      'onUpdate:value': (v: number | null) => { row.a = v ?? 0 },
    }),
  },
  {
    title: 'B 侧位置', key: 'b', width: 110,
    render: (row: any) => h(NInputNumber, {
      value: row.b, size: 'small', min: 1,
      'onUpdate:value': (v: number | null) => { row.b = v ?? 0 },
    }),
  },
]

function addPattern() {
  doc.loading.patterns.push({ code: '', map: [] })
}

function addLoadingRow(p: any) {
  const n = (p.map?.length || 0) + 1
  p.map.push({ spindle_place: n, a: n, b: n })
}

// ---- 锭位映射 ----
const headCols = [
  {
    title: '头号', key: 'head', width: 90,
    render: (row: any) => h(NInputNumber, {
      value: row.head, size: 'small', min: 1,
      'onUpdate:value': (v: number | null) => { row.head = v ?? 0 },
    }),
  },
  {
    title: '段序', key: 'step', width: 90,
    render: (row: any) => h(NInputNumber, {
      value: row.step, size: 'small', min: 1,
      'onUpdate:value': (v: number | null) => { row.step = v ?? 0 },
    }),
  },
  {
    title: '锭位', key: 'position', width: 90,
    render: (row: any) => h(NInputNumber, {
      value: row.position, size: 'small', min: 1,
      'onUpdate:value': (v: number | null) => { row.position = v ?? 0 },
    }),
  },
]

function addHeadMap() {
  doc.heads.head_maps.push({ head_count: 6, steps_per_head: 4, capacity: 24, entries: [] })
}

// 按头数 × 段数生成一份顺序填充的空表，现场只需调整顺序
function fillHeadMap(m: any) {
  const total = (m.head_count || 0) * (m.steps_per_head || 0)
  if (total <= 0) {
    msg.warning('请先填写头数与每头段数')
    return
  }
  m.capacity = total
  m.entries = []
  let pos = 1
  for (let head = 1; head <= m.head_count; head++) {
    for (let step = 1; step <= m.steps_per_head; step++) {
      m.entries.push({ head, step, position: pos++ })
    }
  }
}

// ---- 保存 ----
// 以原始文档为底座组装请求体：read_blocks / handshake / twin / pallets
// 以及本页不认识的字段都原样回传，只覆盖界面实际编辑过的部分。
function buildPayload() {
  return buildSitePayload(doc, rawDoc.value)
}

async function validateOnly() {
  if (!selected.value) return
  validating.value = true
  problems.value = []
  okTip.value = ''
  try {
    const res: any = await http.post(`/edge-nodes/${selected.value.code}/site-config/validate`, buildPayload())
    problems.value = res.data?.problems || []
    if (!problems.value.length) okTip.value = '校验通过，可以保存'
  } catch (e: any) {
    problems.value = [e?.response?.data?.message || e?.message || String(e)]
  } finally {
    validating.value = false
  }
}

async function save() {
  if (!selected.value) return
  saving.value = true
  problems.value = []
  okTip.value = ''
  try {
    const res: any = await http.put(`/edge-nodes/${selected.value.code}/site-config`, buildPayload())
    doc.version = res.data?.version || doc.version
    okTip.value = `已保存为版本 ${doc.version}，等待边端人工确认应用`
    msg.success('配置已下发')
  } catch (e: any) {
    const body = e?.response?.data
    problems.value = body?.data?.problems || [body?.message || e?.message || String(e)]
  } finally {
    saving.value = false
  }
}

// ---- 配置模板 ----
// 模板只是"填写起点"：导入后仍需人工检查再保存下发，
// 与现场配置本身"保存 ≠ 生效、边端人工应用"的语义保持一致。
const showTplList = ref(false)
const showSaveTpl = ref(false)
const tplLoading = ref(false)
const tplSaving = ref(false)
const templates = ref<any[]>([])
const tplStationType = ref<string | null>(null)
const tplForm = reactive({ name: '', station_type: 'winding', description: '' })

const stationTypeOpts = [
  { label: '卷绕', value: 'winding' },
  { label: '外检', value: 'sorting' },
  { label: '包装', value: 'packaging' },
  { label: '仓储', value: 'warehouse' },
]

function fmtTime(s?: string) {
  return s ? new Date(s).toLocaleString('zh-CN', { hour12: false }) : '-'
}

// 模板内容以 JSON 字符串存储；坏模板只影响它自己，不让整页报错
function parseTemplate(t: any): any | null {
  try {
    return JSON.parse(t.config || '{}')
  } catch {
    msg.error(`模板「${t.name}」内容损坏，无法导入`)
    return null
  }
}

const tplCols = [
  { title: '名称', key: 'name', width: 200 },
  {
    title: '工位类型', key: 'station_type', width: 100,
    render: (r: any) => stationTypeOpts.find((o) => o.value === r.station_type)?.label || r.station_type,
  },
  { title: '说明', key: 'description', ellipsis: { tooltip: true } },
  { title: '更新时间', key: 'updated_at', width: 170, render: (r: any) => fmtTime(r.updated_at) },
  {
    title: '操作', key: 'op', width: 130,
    render: (r: any) => h('span', null, [
      h(NButton, {
        size: 'tiny', text: true, type: 'primary',
        onClick: () => importTemplate(r),
      }, () => '导入'),
      h('span', { style: 'margin:0 6px;color:var(--line)' }, '|'),
      h(NButton, {
        size: 'tiny', text: true, type: 'error',
        onClick: () => removeTemplate(r),
      }, () => '删除'),
    ]),
  },
]

async function loadTemplates() {
  tplLoading.value = true
  try {
    const q = tplStationType.value ? `?station_type=${encodeURIComponent(tplStationType.value)}` : ''
    const res: any = await http.get(`/config-templates${q}`)
    templates.value = res.data || []
  } catch (e: any) {
    msg.error('加载模板失败：' + (e?.message || e))
  } finally {
    tplLoading.value = false
  }
}

function openTemplates() {
  showTplList.value = true
  tplStationType.value = selected.value?.type || null
  void loadTemplates()
}

function openSaveTpl() {
  tplForm.name = ''
  tplForm.station_type = selected.value?.type || 'winding'
  tplForm.description = ''
  showSaveTpl.value = true
}

// importTemplate 把模板填进编辑器。整份文档作为底座回传，
// 这样 pallets 等本页不编辑的部分也不会在后续保存时丢失。
function importTemplate(t: any) {
  const payload = parseTemplate(t)
  if (!payload) return
  rawDoc.value = payload
  doc.remark = payload.remark || `由模板「${t.name}」导入`
  doc.plc = (payload.plc || []).map(normalizeDevice)
  doc.loading = normalizeLoading(payload.loading)
  doc.heads = normalizeHeads(payload.heads)
  doc.alarms = (payload.alarms || []).map((r: any) => ({ ...r }))
  problems.value = []
  okTip.value = `已从模板「${t.name}」载入，请检查后保存并下发`
  showTplList.value = false
}

async function saveTpl() {
  if (!tplForm.name.trim()) {
    msg.warning('请填写模板名称')
    return
  }
  tplSaving.value = true
  try {
    // 版本号不进模板：导入后由中心重新分配，旧版本号会让边端误判"已是最新"
    const config = { ...buildPayload(), version: 0 }
    await http.post('/config-templates', {
      name: tplForm.name.trim(),
      station_type: tplForm.station_type,
      description: tplForm.description,
      config,
    })
    msg.success('模板已保存')
    showSaveTpl.value = false
  } catch (e: any) {
    msg.error(e?.response?.data?.message || '保存模板失败')
  } finally {
    tplSaving.value = false
  }
}

async function removeTemplate(t: any) {
  try {
    await http.delete(`/config-templates/${t.id}`)
    msg.success('模板已删除')
    await loadTemplates()
  } catch (e: any) {
    msg.error(e?.response?.data?.message || '删除模板失败')
  }
}
</script>

<style scoped>
.site-config { display: flex; gap: 16px; min-height: calc(100vh - 120px); }
.node-list {
  width: 220px; flex-shrink: 0; background: var(--plate); border-radius: 2px;
  border: 1px solid var(--line); padding: 12px;
}
.list-title { font-size: 12px; color: var(--steel); font-weight: 600; margin-bottom: 8px; }
.node-item {
  padding: 8px 10px; border-radius: 2px; cursor: pointer; margin-bottom: 4px;
  border: 1px solid transparent; transition: background 0.15s, border-color 0.15s;
}
.node-item:hover { background: var(--plate-soft); }
.node-item.active { background: var(--igh-red-tint); border-color: var(--igh-red-line); box-shadow: inset 3px 0 0 var(--igh-red); }
.node-item.active .node-name,
.node-item.active .node-meta { color: var(--igh-red); }
.node-name { font-size: 13px; color: var(--graphite); }
.node-meta { display: flex; justify-content: space-between; align-items: center; font-size: 11px; color: var(--steel); margin-top: 2px; }
.editor { flex: 1; min-width: 0; }

.device-list { display: flex; flex-direction: column; gap: 10px; }
.device-card { background: var(--plate); border: 1px solid var(--line); border-radius: 2px; padding: 12px; margin-bottom: 10px; }
.device-head { display: flex; justify-content: space-between; align-items: center; }
.device-code { font-family: var(--font-mono); font-weight: 600; font-size: 13px; }
.mono { font-family: var(--font-mono); font-size: 12px; }
.twin-title { font-size: 12px; font-weight: 600; color: var(--graphite); }
.device-host { color: var(--steel); font-size: 12px; }
.hint { color: var(--steel); font-size: 12px; }
.problems { margin: 6px 0 0 18px; padding: 0; }
.problems li { font-size: 12px; line-height: 1.7; }
</style>

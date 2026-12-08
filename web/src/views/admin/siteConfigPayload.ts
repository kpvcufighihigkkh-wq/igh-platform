// 现场配置（PLC 点表）与后端 siteconfig.Document 之间的转换。
//
// 为什么单独抽成纯函数：
//  1. 保存 = 整份回写。点表里除了本页能编辑的字段，还有 read_blocks、
//     handshake、twin 以及未来新增的字段；如果每次保存都"只挑认识的字段
//     重建"，这些字段会在用户改一个名字时被静默丢掉。所以统一以原对象
//     为底、只覆盖界面编辑字段。
//  2. 这段逻辑一旦出错，现象是"保存成功但 PLC 读不到数据"，界面上看不出来，
//     必须能用不依赖浏览器的测试守住。
//
// 约定：前端辅助字段一律以 _ 开头（_single / _hadRepeat / _hadPollGroups），
// 回传前统一剥掉，不会进入后端 JSON。

export interface AnyObj {
  [key: string]: any
}

// PLCPoint 的五个字段在 Go 结构体里漏了 json tag（历史遗留），
// 实际落库/下发的键是大写 Name/Type/Length/Bit/Direction。
// 这里统一收敛到文档里的 lowercase 写法：
//  - 读取时两种写法都认，避免界面上字段名全是空白
//  - 写回时只保留 lowercase，防止 Direction 与 direction 两个键同时存在
// 后端 encoding/json 对小写键按字段名匹配（大小写不敏感），因此链路不受影响。
const POINT_KEY_ALIASES: Array<[string, string]> = [
  ['Name', 'name'],
  ['Type', 'type'],
  ['Length', 'length'],
  ['Bit', 'bit'],
  ['Direction', 'direction'],
]

export function normalizePoint(p: AnyObj): AnyObj {
  const out: AnyObj = { ...(p || {}) }
  for (const [upper, lower] of POINT_KEY_ALIASES) {
    if (out[lower] === undefined && out[upper] !== undefined) out[lower] = out[upper]
    delete out[upper]
  }
  return out
}

// normalizeDevice 把后端设备补齐成可编辑结构。
// 注意保留 _hadRepeat / _hadPollGroups：原始配置里"完全没有这个字段"
// 与"有但为空"语义不同，重建时需要区分，避免凭空多写一个 repeat / poll_groups。
export function normalizeDevice(d: AnyObj): AnyObj {
  const dev: AnyObj = { ...(d || {}) }
  dev._hadPollGroups = Array.isArray(d?.poll_groups)
  dev.poll_groups = (d?.poll_groups || []).map((g: AnyObj) => {
    const repeat = g.repeat || null
    return {
      ...g,
      name: g.name ?? '',
      interval_ms: g.interval_ms || 500,
      db: g.db || 0,
      start: g.start || 0,
      length: g.length || 0,
      repeat: {
        ...(repeat || {}),
        count: repeat?.count || 0,
        stride: repeat?.stride || 0,
        // 没有 sides 时给一份可编辑的左右偏移；_single 用来说明这是单面锭位
        sides: repeat?.sides ?? { left: { offset: 0 }, right: { offset: 0 } },
      },
      points: (g.points || []).map(normalizePoint),
      _hadRepeat: !!repeat,
      // 没有 repeat 或 repeat.sides 为空都按单面处理：
      // 凭空调出左右两侧会把同一块数据读两遍，现场没有依据。
      _single: !repeat || repeat.sides == null,
    }
  })
  return dev
}

export function normalizeLoading(l: AnyObj | null): AnyObj {
  if (!l) return { capacity: 24, patterns: [] }
  return {
    ...l,
    capacity: l.capacity || 24,
    // 行对象逐个复制：编辑不能反写原始文档，否则"原样回传"只剩编辑后的值
    patterns: (l.patterns || []).map((p: AnyObj) => ({
      ...p,
      map: (p.map || []).map((row: AnyObj) => ({ ...row })),
    })),
  }
}

export function normalizeHeads(h: AnyObj | null): AnyObj {
  if (!h) return { head_maps: [] }
  return {
    ...h,
    head_maps: (h.head_maps || []).map((m: AnyObj) => ({
      ...m,
      entries: (m.entries || []).map((e: AnyObj) => ({ ...e })),
    })),
  }
}

// stripHelpers 删除本页的辅助字段，保留后端字段（含未识别字段）。
function stripHelpers(obj: AnyObj): AnyObj {
  const out: AnyObj = {}
  for (const k of Object.keys(obj)) {
    if (!k.startsWith('_')) out[k] = obj[k]
  }
  return out
}

function buildDevice(d: AnyObj): AnyObj {
  const out = stripHelpers({ ...d })
  out.code = d.code ?? ''
  out.model = d.model ?? ''
  out.host = d.host ?? ''
  out.port = d.port ?? 0
  out.rack = d.rack ?? 0
  out.slot = d.slot ?? 0
  out.protocol = d.protocol || 's7'

  const groups = (d.poll_groups || []).map(buildGroup)
  // 只配了 read_blocks 的设备，界面上从未出现 poll_groups：
  // 保持原样，不要塞一个空数组改变配置形状。
  if (d._hadPollGroups || groups.length > 0) {
    out.poll_groups = groups
  } else {
    delete out.poll_groups
  }
  return out
}

function buildGroup(g: AnyObj): AnyObj {
  const out = stripHelpers({ ...g })
  out.name = g.name ?? ''
  out.interval_ms = g.interval_ms ?? 500
  out.db = g.db ?? 0
  out.start = g.start ?? 0
  out.length = g.length ?? 0
  out.points = (g.points || []).map((p: AnyObj) => stripHelpers({ ...p }))

  // repeat 的三种形态必须区分开：
  //   原本没有 repeat + 未填步长 → 不输出 repeat
  //   原本有 repeat            → 原样保留其余键，只覆盖界面编辑的 count/stride/sides
  //   原本没有 + 用户填了      → 按填写值生成
  const count = g.repeat?.count || 0
  const stride = g.repeat?.stride || 0
  if (g._hadRepeat || count > 0 || stride > 0) {
    out.repeat = {
      ...(g.repeat || {}),
      count,
      stride,
      sides: g._single ? null : (g.repeat?.sides ?? null),
    }
  } else {
    delete out.repeat
  }
  return out
}

// buildPayload 组装 PUT /edge-nodes/:code/site-config 的请求体。
//
// original 是 GET 返回的原始文档，用作顶层底座：pallets 等本页不编辑的
// 部分借此原样回传。
export function buildPayload(doc: AnyObj, original?: AnyObj | null): AnyObj {
  const payload: AnyObj = { ...(original || {}) }
  payload.remark = doc.remark ?? ''
  payload.plc = (doc.plc || []).map(buildDevice)

  payload.loading = doc.loading?.patterns?.length
    ? { ...(original?.loading || {}), ...doc.loading }
    : null
  payload.heads = doc.heads?.head_maps?.length
    ? { ...(original?.heads || {}), ...doc.heads }
    : null
  payload.alarms = (doc.alarms || []).map((r: AnyObj) => ({ ...r }))
  return payload
}

// expandPointKeys 展开一个设备的点地址键，与后端 config.ExpandGroup 一致。
//
// 告警规则按这个键匹配边端 /edge/plc/values 的快照；后端保存时会再校验
// 一次，这里只负责把"能选的键"列出来，不参与取值判断。
// 形态：group/field、group/W1/field、group/W1/left/field。
export function expandPointKeys(dev: AnyObj): string[] {
  const out: string[] = []
  for (const g of dev?.poll_groups || []) {
    const group = g?.name ?? ''
    const repeat = g?.repeat
    // 与 buildGroup 的判定保持一致：只有真正会写进配置的 repeat 才按锭位展开
    const hasRepeat = !!g?._hadRepeat || (repeat?.count || 0) > 0 || (repeat?.stride || 0) > 0
    const names = (g?.points || []).map((p: AnyObj) => p?.name).filter(Boolean)
    if (!hasRepeat) {
      for (const name of names) out.push(`${group}/${name}`)
      continue
    }
    const count = repeat?.count || 0
    for (let i = 1; i <= count; i++) {
      if (g?._single) {
        for (const name of names) out.push(`${group}/W${i}/${name}`)
      } else {
        for (const name of names) {
          out.push(`${group}/W${i}/left/${name}`)
          out.push(`${group}/W${i}/right/${name}`)
        }
      }
    }
  }
  return out
}

// pointAbsoluteOffset 是现场核对地址用的绝对字节偏移。
// 与 PLC 实际寻址一致：block 起始 + 字段偏移（重复布局另加 i*步长 + 侧别偏移）。
export function pointAbsoluteOffset(g: AnyObj, p: AnyObj): number {
  return Number(g?.start || 0) + Number(p?.offset || 0)
}

// pointWidth 与后端 pointWidth 保持一致，仅用于前端越界提示；
// 最终校验以中心/边端后端为准，这里不做拦截。
export function pointWidth(p: AnyObj): number {
  switch (p?.type) {
    case 'bool':
    case 'byte':
    case 'uint8':
    case 'int8':
      return 1
    case 'int16':
    case 'uint16':
      return 2
    case 'int32':
    case 'uint32':
    case 'float32':
      return 4
    case 'float64':
      return 8
    case 'string':
      return Number(p?.length || 0)
    default:
      return 0
  }
}

// outOfUdtPoints 列出超出 UDT 边界的字段。udtSize 为 0（没有 twin）时不做判断。
export function outOfUdtPoints(g: AnyObj, udtSize: number): AnyObj[] {
  if (!udtSize) return []
  return (g?.points || []).filter((p: AnyObj) => {
    const w = pointWidth(p)
    return w > 0 && Number(p?.offset || 0) + w > udtSize
  })
}

// twinSummary 是双胞胎布局的只读摘要。
// 不提供编辑：偏移写错会把左右两侧的数据读串，必须走完整导入流程。
export function twinSummary(t: AnyObj | null): AnyObj | null {
  if (!t) return null
  return {
    udt_size: t.udt_size ?? 0,
    stride: t.stride ?? 0,
    count: t.count ?? 0,
    sides: t.sides
      ? { left: t.sides.left?.offset ?? 0, right: t.sides.right?.offset ?? 0 }
      : null,
  }
}

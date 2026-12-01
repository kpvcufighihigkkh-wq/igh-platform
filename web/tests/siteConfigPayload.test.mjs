// 现场配置 payload 的纯逻辑测试。
//
// 为什么单独测这个模块：保存现场配置会整份回写，前端一旦"只挑认识的字段
// 重建"，read_blocks / handshake / twin 就会在保存时被静默丢掉，
// 而界面看起来一切正常，直到 PLC 读不到数据才发现。
// 用 node --test 跑（Node 24 原生剥离 TS 类型，不引入新依赖）。
import test from 'node:test'
import assert from 'node:assert/strict'

import {
  normalizeDevice,
  buildPayload,
  pointAbsoluteOffset,
  pointWidth,
  outOfUdtPoints,
  twinSummary,
} from '../src/views/admin/siteConfigPayload.ts'

// rawDevice 模拟中心 GET /edge-nodes/:code/site-config 返回的真实设备：
// 含 read_blocks、handshake、twin，以及若干前端不认识的字段。
function rawDevice() {
  return {
    code: 'winder-L01',
    model: 'tmt_winder',
    host: '192.168.5.101',
    port: 102,
    rack: 0,
    slot: 1,
    protocol: 's7',
    description: '01线 / fdy / TMT',
    read_blocks: [{ db: 555, start: 0, size: 64, tag: 'winder' }],
    handshake: [
      { wait: { point: 'DatiBobine_DaWinder.Start', value: 1 }, action: 'read' },
      { write: { point: 'DatiBobine_DaWinder.Done', value: 1 } },
    ],
    twin: {
      udt_size: 92,
      stride: 198,
      count: 24,
      offset_even: 96,
      offset_end_even: 10,
      offset_odd: 4,
      offset_end_odd: 102,
      sides: { left: { offset: 96 }, right: { offset: 4 } },
      semantics: '来自 h028.sql',
    },
    vendor_extension: { keep: true },
    poll_groups: [
      {
        name: 'winder_data',
        interval_ms: 500,
        db: 555,
        start: 0,
        length: 4752,
        repeat: {
          count: 24,
          stride: 198,
          sides: { left: { offset: 96 }, right: { offset: 4 } },
        },
        points: [
          { name: 'DatiBobine_DaWinder.Doff_No', offset: 8, type: 'uint16', direction: 'read', bit: 0 },
          { name: 'DatiBobine_DaWinder.Done', offset: 10, type: 'bool', direction: 'write', bit: 3 },
        ],
      },
    ],
  }
}

function docFrom(device) {
  return {
    version: 7,
    remark: '',
    plc: [normalizeDevice(device)],
    loading: { capacity: 24, patterns: [] },
    heads: { head_maps: [] },
  }
}

test('buildPayload 保留 read_blocks / handshake / twin 与未知字段', () => {
  const raw = rawDevice()
  const doc = docFrom(raw)
  const payload = buildPayload(doc, { pallets: { layouts: [{ code: 'p1' }] } })

  const dev = payload.plc[0]
  assert.deepEqual(dev.read_blocks, raw.read_blocks)
  assert.deepEqual(dev.handshake, raw.handshake)
  assert.deepEqual(dev.twin, raw.twin)
  assert.equal(dev.description, raw.description)
  assert.deepEqual(dev.vendor_extension, raw.vendor_extension)
  // 顶层未编辑的 pallets 也要原样回传
  assert.deepEqual(payload.pallets, { layouts: [{ code: 'p1' }] })
})

test('buildPayload 去掉前端辅助字段，保留 point 的 direction / bit', () => {
  const doc = docFrom(rawDevice())
  const g = doc.plc[0].poll_groups[0]
  assert.equal(g._single, false)
  assert.equal(g._hadRepeat, true)

  const out = buildPayload(doc).plc[0]
  const og = out.poll_groups[0]
  assert.equal('_single' in og, false)
  assert.equal('_hadRepeat' in og, false)
  assert.equal(og.points[1].direction, 'write')
  assert.equal(og.points[1].bit, 3)
  assert.deepEqual(og.points, rawDevice().poll_groups[0].points)
})

test('buildPayload 只覆盖界面编辑的字段', () => {
  const doc = docFrom(rawDevice())
  doc.plc[0].poll_groups[0].points[0].name = 'DatiBobine_DaWinder.Doff_No2'
  doc.plc[0].poll_groups[0].points[0].direction = 'write'

  const dev = buildPayload(doc).plc[0]
  assert.equal(dev.poll_groups[0].points[0].name, 'DatiBobine_DaWinder.Doff_No2')
  assert.equal(dev.poll_groups[0].points[0].direction, 'write')
  // 其余字段不受影响
  assert.deepEqual(dev.read_blocks, rawDevice().read_blocks)
  assert.deepEqual(dev.twin, rawDevice().twin)
  assert.equal(dev.poll_groups[0].points[1].name, 'DatiBobine_DaWinder.Done')
})

test('单面锭位：_single 为 true 时 repeat.sides 置 null', () => {
  const doc = docFrom(rawDevice())
  doc.plc[0].poll_groups[0]._single = true
  const og = buildPayload(doc).plc[0].poll_groups[0]
  assert.equal(og.repeat.sides, null)
  assert.equal(og.repeat.count, 24)
})

test('原本没有 repeat 的分组：不填步长就不凭空生成 repeat', () => {
  const raw = rawDevice()
  delete raw.twin
  raw.poll_groups[0] = {
    name: 'plain', interval_ms: 500, db: 100, start: 4, length: 8,
    points: [{ name: 'A', offset: 0, type: 'uint16', direction: 'read' }],
  }
  const doc = docFrom(raw)
  assert.equal(doc.plc[0].poll_groups[0]._hadRepeat, false)

  const untouched = buildPayload(doc).plc[0].poll_groups[0]
  assert.equal('repeat' in untouched, false)

  doc.plc[0].poll_groups[0].repeat.count = 2
  doc.plc[0].poll_groups[0].repeat.stride = 16
  const edited = buildPayload(doc).plc[0].poll_groups[0]
  assert.deepEqual(edited.repeat, { count: 2, stride: 16, sides: null })
})

test('没有 poll_groups 的设备（只有 read_blocks）不会被塞入空 poll_groups', () => {
  const raw = rawDevice()
  delete raw.poll_groups
  const doc = docFrom(raw)
  const dev = buildPayload(doc).plc[0]
  assert.equal('poll_groups' in dev, false)
  assert.deepEqual(dev.read_blocks, raw.read_blocks)
})

test('loading / heads 为空时下发 null，不清空对方字段', () => {
  const payload = buildPayload(docFrom(rawDevice()), { loading: null, heads: null })
  assert.equal(payload.loading, null)
  assert.equal(payload.heads, null)
})

test('绝对地址 = group.start + point.offset', () => {
  assert.equal(pointAbsoluteOffset({ start: 4 }, { offset: 8 }), 12)
  assert.equal(pointAbsoluteOffset({ start: 0 }, { offset: 0 }), 0)
})

test('字段越界提示：按类型宽度判断是否超出 UDT', () => {
  assert.equal(pointWidth({ type: 'bool' }), 1)
  assert.equal(pointWidth({ type: 'uint16' }), 2)
  assert.equal(pointWidth({ type: 'uint32' }), 4)
  assert.equal(pointWidth({ type: 'float64' }), 8)
  assert.equal(pointWidth({ type: 'string', length: 12 }), 12)

  const g = {
    points: [
      { name: 'ok', offset: 90, type: 'uint16' },
      { name: 'over', offset: 91, type: 'uint16' },
    ],
  }
  const over = outOfUdtPoints(g, 92)
  assert.equal(over.length, 1)
  assert.equal(over[0].name, 'over')
  // 没有 twin 时不做越界判断
  assert.deepEqual(outOfUdtPoints(g, 0), [])
})

test('兼容 PLCPoint 缺 json tag 的大写键，写回只保留 lowercase', () => {
  const raw = rawDevice()
  // 这是中心库里真实存在的形态（Go 结构体 Name/Type/Length/Bit/Direction 无 json tag）
  raw.poll_groups[0].points = [
    { Name: 'DatiBobine_DaWinder.Doff_No', offset: 8, Type: 'uint16', Length: 0, Bit: 0, Direction: 'read' },
  ]
  const doc = docFrom(raw)

  const p = doc.plc[0].poll_groups[0].points[0]
  assert.equal(p.name, 'DatiBobine_DaWinder.Doff_No')
  assert.equal(p.type, 'uint16')
  assert.equal(p.direction, 'read')

  const out = buildPayload(doc).plc[0].poll_groups[0].points[0]
  assert.equal(out.name, 'DatiBobine_DaWinder.Doff_No')
  assert.equal(out.direction, 'read')
  for (const upper of ['Name', 'Type', 'Length', 'Bit', 'Direction']) {
    assert.equal(upper in out, false, `${upper} 不应与 lowercase 键同时存在`)
  }
})

test('twin 只读摘要包含 udt_size / stride / count / sides', () => {
  const s = twinSummary(rawDevice().twin)
  assert.equal(s.udt_size, 92)
  assert.equal(s.stride, 198)
  assert.equal(s.count, 24)
  assert.equal(s.sides.left, 96)
  assert.equal(s.sides.right, 4)
  assert.equal(twinSummary(null), null)
})

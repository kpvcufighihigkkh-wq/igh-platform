import { test, expect, type Page } from '@playwright/test'

// 边端四个工位页的**页面级**端到端测试。
//
// 与 edge-stations.spec.ts 的分工：
//   那个文件验证"边端只暴露本工位"这条框架约束（标记注入、路由裁剪）；
//   这里逐页验证页面本身——本页该有什么、不该有什么、错误工位是否真的进不来。
//
// 连的是真实边端二进制（8191~8194），不是 Vite：工位页是编进二进制的，
// Vite 下任何 /station/<type> 都能渲染，测不出边端行为。
//
// 前置（缺一不可，见仓库 e2e 说明）：
//   make web-build                          重建前端并拷进 internal/edge/app/dist
//   go build -o bin/igh-edge-e2e.exe ./cmd/edge
//   cd web && npm run e2e:prepare           生成 tmp/e2e-edges
//
// 端口表与 prepare-edges.mjs 同源。这里刻意不从 edge-stations.spec.ts
// import：import 一个 spec 文件会把它自己的 test() 再注册一遍，用例数翻倍。
const EDGES = {
  winding: 'http://127.0.0.1:8191',
  sorting: 'http://127.0.0.1:8192',
  packaging: 'http://127.0.0.1:8193',
  warehouse: 'http://127.0.0.1:8194',
} as const

type Kind = keyof typeof EDGES

const OWN_PATH: Record<Kind, string> = {
  winding: '/station/winding',
  sorting: '/station/sorting',
  packaging: '/station/packaging',
  warehouse: '/station/warehouse',
}

async function openStation(page: Page, kind: Kind) {
  await page.goto(EDGES[kind] + '/')
  await page.waitForLoadState('domcontentloaded')
}

// prepare-edges.mjs 把 server.url 改成不可达的 127.0.0.1:9，
// 注册必然失败，所以三张带在线指示的工位页都应稳定显示离线。
// 仓库工位（WarehouseOp.vue）的 header 只有用户名与时钟，没有在线标签——
// 这是产品缺口，不是测试漏写，因此这里不臆造断言。
async function expectOffline(page: Page) {
  await expect(page.locator('.station-header .n-tag')).toHaveText(/离线 · 待同步 \d+ 条/, {
    timeout: 10000,
  })
  // 离线时整块工作区降饱和：状态不能只藏在右上角一个小标签里
  await expect(page.locator('.station > .body')).toHaveClass(/dim/)
}

test.describe('边端卷绕工位', () => {
  test('本页结构与仿真批次', async ({ page }) => {
    await openStation(page, 'winding')

    await expect(page.getByRole('heading', { name: '卷绕工位' })).toBeVisible()
    await expect(page.locator('.nameplate-sub')).toHaveText('WINDING · 卷绕区域')

    await expect(page.getByRole('heading', { name: '当前批次' })).toBeVisible()
    // 边端 SeedSimulation 固定建这一条批次；显示别的说明读的不是本地库
    await expect(page.getByText('SIM-LOT-001')).toBeVisible({ timeout: 10000 })

    // 今日落纱 / 今日丝饼 是计数，不写死具体数字：
    // 仿真每约 25 秒产一次落筒，固定值会随执行时长失效。
    const stats = page.locator('.stat-panel .stat-value')
    await expect(stats.nth(0)).toHaveText(/^\d+$/)
    await expect(stats.nth(1)).toHaveText(/^\d+$/)

    // PLC 数据只在"正常/延迟"之间切换，两者都是合法状态
    await expect(page.getByText('PLC 数据', { exact: true })).toBeVisible()
    await expect(stats.nth(2)).toHaveText(/正常|延迟/)

    // 当班统计：按班次窗口从本地落纱记录求和。
    // 仿真持续落筒，计数是数字；若落纱记录超过前端一次能取全的上限，
    // 页面会显示"—"并给出说明（这是诚实的不可用态，不是加载失败），两者都接受。
    await expect(page.getByText('当班落纱', { exact: true })).toBeVisible()
    await expect(page.getByText('当班丝饼', { exact: true })).toBeVisible()
    await expect(stats.nth(3)).toHaveText(/^(\d+|—)$/)
    await expect(stats.nth(4)).toHaveText(/^(\d+|—)$/)
    await expect(page.getByText(/当前班次 · (早|中|夜)班/)).toBeVisible()

    // 近 7 日趋势：有数据逐日列出；没数据必须是明确空态而不是一片空白
    await expect(page.getByRole('heading', { name: /近 7 日产量/ })).toBeVisible()
    await expect(
      page.locator('.trend-item').first().or(page.getByText('暂无统计 · 后端近 7 日无落纱记录')),
    ).toBeVisible({ timeout: 10000 })

    await expect(page.getByRole('heading', { name: '最近落纱' })).toBeVisible()
    await expect(page.getByRole('heading', { name: '料车' })).toBeVisible()
    // 不在这里断言"暂无落纱记录"：仿真点表 Doff_No 持续变化，
    // 边端会不断本地落库，这条断言只会在测试跑得快时通过。
  })

  // 真实内容断言：等仿真落筒落进本地库后，"最近落纱"与"近 7 日趋势"
  // 必须渲染出真实行，而不只是空容器。
  //
  // 这正是"读错数据形状"那类回归的盲区：把 {items,total} 当成裸数组
  // （或反过来）时页面不报错，只是整块空白；只断言标题/容器存在同样是绿的。
  //
  // 等待时间说明：仿真按 25 秒周期逐机位落筒，边端进程由 Playwright
  // 在用例前拉起，首批落纱约 20 秒后才出现；趋势面板每 30 秒才重取一次，
  // 所以单测超时放宽到 90 秒。不写死机位名/条数——那些由后端真实产出，
  // 固定值会随执行时长失效。
  test('仿真落筒后落纱列表与近 7 日趋势渲染真实记录', async ({ page }) => {
    test.setTimeout(90_000)
    await openStation(page, 'winding')

    const firstDoff = page.locator('.list-panel .list-item').first()
    await expect(firstDoff).toBeVisible({ timeout: 60_000 })
    // 一行落纱必须四项齐全：机位名 / 落筒号 / 锭数 / 时间。
    // 任一项读不到（字段名或形状变化）都会在这里暴露，而不是静默空白。
    await expect(firstDoff.locator('.mono').nth(0)).toHaveText(/\/W\d+/)
    await expect(firstDoff.locator('.mono').nth(1)).toHaveText(/^#\d+$/)
    await expect(firstDoff.locator('.mono').nth(2)).toHaveText(/^\d+ 锭$/)
    await expect(firstDoff.locator('.muted')).toHaveText(/\d{2}:\d{2}:\d{2}/)

    // 趋势接口 /stats/daily-output 返回的是裸数组：解析正确时才有逐日条目，
    // 解析错时只会在 30 秒刷新后仍是"暂无统计"。
    const trendItem = page.locator('.trend-item').first()
    await expect(trendItem).toBeVisible({ timeout: 60_000 })
    await expect(trendItem.locator('.mono').nth(1)).toHaveText(/^\d+ 落$/)
    await expect(trendItem.locator('.mono').nth(2)).toHaveText(/^\d+ 锭$/)
    // 合计行是真实条目求和的结果；它出现即证明趋势数组非空且被正确解析。
    // 模板里该 span 前后各有一个换行产生的空格，正则放行首尾空白。
    await expect(page.locator('.trend-sum')).toHaveText(/^\s*合计 \d+ 落 \/ \d+ 锭\s*$/)
  })

  test('未读到料车 RFID 时装车禁用', async ({ page }) => {
    await openStation(page, 'winding')

    // 仿真点表没有 Trolley/RFID 字段，页面读到的料车号恒为 null
    await expect(page.getByText(/当前料车/)).toBeVisible({ timeout: 10000 })
    await expect(page.getByText('未读到')).toBeVisible()
    await expect(page.getByRole('button', { name: '装车' })).toBeDisabled()
  })

  test('无中心连接时显示离线与降饱和', async ({ page }) => {
    await openStation(page, 'winding')
    await expectOffline(page)
  })

  test('不渲染其它工位的专属元素', async ({ page }) => {
    await openStation(page, 'winding')

    // 只断言"别的工位页不会混进来"，不依赖本页的具体布局
    for (const name of ['外检工位', '包装工位', '仓库工位']) {
      await expect(page.getByRole('heading', { name })).toHaveCount(0)
    }
    await expect(page.getByPlaceholder('扫描丝锭标签')).toHaveCount(0)
    await expect(page.locator('.btn-grade')).toHaveCount(0)
    await expect(page.locator('.cell')).toHaveCount(0)
  })

  test('访问其它工位与管理端路径都回落本页', async ({ page }) => {
    await openStation(page, 'winding')

    // 边端路由表只注册本工位，catch-all 负责把其它路径送回来。
    // 这是"错误工位页不会出现在边端"的实际保障，比逐个断言元素更根本。
    for (const path of ['/station/sorting', '/board/overview']) {
      await page.goto(EDGES.winding + path)
      await expect(page).toHaveURL(/\/station\/winding$/)
      await expect(page.getByRole('heading', { name: '卷绕工位' })).toBeVisible()
    }
  })
})

test.describe('边端外检工位', () => {
  test('扫码框自动聚焦、判级区完整', async ({ page }) => {
    await openStation(page, 'sorting')

    await expect(page.getByRole('heading', { name: '外检工位' })).toBeVisible()
    await expect(page.locator('.nameplate-sub')).toHaveText('SORTING · 外检区域')

    const scan = page.getByPlaceholder('扫描丝锭标签')
    await expect(scan).toBeVisible({ timeout: 10000 })
    // 工人上手就是扫，焦点不能还要自己点
    await expect(scan).toBeFocused()
    await expect(page.getByText('等待扫码')).toBeVisible()

    for (const h of ['丝锭', '判级', '缺陷（可多选）', '等级统计']) {
      await expect(page.getByRole('heading', { name: h })).toBeVisible()
    }

    // 未扫码：详情与统计都给空态，而不是留一片空白
    await expect(page.getByText('扫码后显示丝锭信息')).toBeVisible()
    await expect(page.getByText('暂无数据')).toBeVisible()

    for (const g of ['AAA', 'AA', 'AA1', 'AA2', 'A1', 'A']) {
      await expect(page.getByRole('button', { name: g, exact: true })).toBeVisible()
    }

    // 边端种子内置 7 个缺陷代码
    await expect(page.locator('.btn-defect')).toHaveCount(7)

    // 没有定位到丝锭就不该允许判级
    await expect(page.getByRole('button', { name: /提交判级/ })).toBeDisabled()
  })

  test('扫到不存在的编码给出明确提示', async ({ page }) => {
    await openStation(page, 'sorting')

    const scan = page.getByPlaceholder('扫描丝锭标签')
    await scan.fill('NOT-EXIST-CODE')
    await scan.press('Enter')

    await expect(page.getByText(/查无此丝锭/)).toBeVisible({ timeout: 10000 })
    await expect(page.getByRole('button', { name: /提交判级/ })).toBeDisabled()
  })

  test('无中心连接时显示离线与降饱和', async ({ page }) => {
    await openStation(page, 'sorting')
    await expectOffline(page)
  })

  test('不渲染其它工位的专属元素', async ({ page }) => {
    await openStation(page, 'sorting')

    await expect(page.getByRole('heading', { name: '卷绕工位' })).toHaveCount(0)
    await expect(page.getByRole('button', { name: '装车' })).toHaveCount(0)
    await expect(page.locator('.cell')).toHaveCount(0)
  })
})

test.describe('边端包装工位', () => {
  test('按配置渲染 std48 垛型', async ({ page }) => {
    await openStation(page, 'packaging')

    await expect(page.getByRole('heading', { name: '包装工位' })).toBeVisible()
    await expect(page.locator('.nameplate-sub')).toHaveText('PACKAGING · 包装区域')

    await expect(page.getByRole('heading', { name: '当前栈板' })).toBeVisible()
    // 垛型来自现场配置（prepare-edges 写入 std48：6 层 × 4 位 × 2 锭）
    await expect(page.locator('.layout-tag')).toHaveText('std48', { timeout: 10000 })
    await expect(page.getByText(/已装\s*0\s*\/\s*48\s*锭/)).toBeVisible()

    for (const l of ['L1', 'L2', 'L3', 'L4', 'L5', 'L6']) {
      await expect(page.locator('.layers').getByText(l, { exact: true })).toBeVisible()
    }
    // 6 层 × 4 个装载位
    await expect(page.locator('.cell')).toHaveCount(24)

    await expect(page.getByRole('heading', { name: '当前订单' })).toBeVisible()
    await expect(page.getByText('暂无进行中的订单')).toBeVisible()

    await expect(page.getByRole('heading', { name: 'PLC 已装锭数' })).toBeVisible()
    // 仿真点表没有 BobbinCount 字段时不显示冻结的旧值，而是显示"—"；
    // 首轮轮询尚未完成时页面会短暂显示"PLC 未连接"，两者都接受。
    await expect(page.getByText(/PLC 未连接|^—$/)).toBeVisible({ timeout: 10000 })

    // 没有栈板记录 → 补打标签无从下手，必须禁用而不是弹空表单
    await expect(page.getByRole('button', { name: '补打标签' })).toBeDisabled()

    await expect(page.getByRole('heading', { name: '最近栈板' })).toBeVisible()
    await expect(page.getByText('暂无栈板记录')).toBeVisible()

    // 历史打包单：边端种子不造包装单，真实空态就应是"暂无打包记录"，
    // 且只有一页——两个翻页按钮都必须禁用，不能出现可点但无数据的假翻页。
    await expect(page.getByRole('heading', { name: '历史打包单' })).toBeVisible()
    // 表头与列是页面结构的一部分：列缺失会让"有数据时"也读不到字段，
    // 这里先把五列表头钉住。
    for (const h of ['单号', '状态', '批次', '托盘', '时间']) {
      await expect(page.locator('.hist-thead').getByText(h, { exact: true })).toBeVisible()
    }
    // 条数来自后端真实返回的 total（当前无种子 → 0），并与翻页页码自洽。
    // 一旦以后有打包单，这里会变成非 0，提醒把下面的空态断言换成"行可见"。
    await expect(page.locator('.history-panel .total')).toHaveText('共 0 条')
    await expect(page.locator('.pager .page-idx')).toHaveText('1 / 1')
    await expect(page.getByText('暂无打包记录')).toBeVisible()
    await expect(page.getByRole('button', { name: '上一页' })).toBeDisabled()
    await expect(page.getByRole('button', { name: '下一页' })).toBeDisabled()

    // 事实说明（不是放宽断言）：订单/栈板这两块**依赖种子数据**——
    // 边端 SeedSimulation 不建 packing_orders/pallets，包装机也不在本
    // 仿真点表里，所以它们只能断言真实空态。等有了种子，应补
    // "当前订单进度/最近栈板行可见"的非空断言，而不是删除这些空态断言。
  })

  test('无中心连接时显示离线与降饱和', async ({ page }) => {
    await openStation(page, 'packaging')
    await expectOffline(page)
  })

  test('不渲染其它工位的专属元素', async ({ page }) => {
    await openStation(page, 'packaging')

    await expect(page.getByRole('heading', { name: '卷绕工位' })).toHaveCount(0)
    await expect(page.getByPlaceholder('扫描丝锭标签')).toHaveCount(0)
    await expect(page.locator('.btn-grade')).toHaveCount(0)
  })
})

test.describe('边端仓库工位', () => {
  test('库位区与操作区渲染，未选库位时按钮禁用', async ({ page }) => {
    await openStation(page, 'warehouse')

    await expect(page.getByRole('heading', { name: '仓库工位' })).toBeVisible()
    await expect(page.locator('.nameplate-sub')).toHaveText('WAREHOUSE · 仓储区域')

    for (const t of ['库位状态', '统计', '操作', '待入库料车']) {
      await expect(page.getByText(t, { exact: true })).toBeVisible()
    }

    for (const label of ['空闲', '占用', '预留', '占用率']) {
      await expect(page.getByText(label, { exact: true })).toBeVisible()
    }
    // 没有仓库/库位数据时占用率为 0%，而不是空白或 NaN
    await expect(page.getByText('0%', { exact: true })).toBeVisible()

    // 库位网格区渲染的是**真实空态**：/warehouses 返回空列表时显示
    // "暂无仓库数据"，而不是留一块空白让人以为是加载失败。
    //
    // 该页数据依赖种子：边端的仓库与库位只由中心下发（E2E 把 server.url
    // 指向不可达地址，同步不会发生），SeedSimulation 也不建仓库。
    // 因此这里只能断言空态；若将来边端自带种子，这条会失败，
    // 正好提醒改成"网格节点/占用行可见"的非空断言——绝不改成假绿。
    await expect(page.getByText('暂无仓库数据')).toBeVisible({ timeout: 10000 })

    // 手动入库/出库必须先点选库位
    await expect(page.getByText(/先在库位图上点选/)).toBeVisible({ timeout: 10000 })
    await expect(page.getByRole('button', { name: '手动入库' })).toBeDisabled()
    await expect(page.getByRole('button', { name: '手动出库' })).toBeDisabled()

    // 没有库位可点选，入库/出库成功分支在这一侧不可测（管理端仓库页覆盖网格与操作）。
  })

  test('不渲染其它工位的专属元素', async ({ page }) => {
    await openStation(page, 'warehouse')

    await expect(page.getByRole('heading', { name: '卷绕工位' })).toHaveCount(0)
    await expect(page.getByPlaceholder('扫描丝锭标签')).toHaveCount(0)
    await expect(page.locator('.btn-grade')).toHaveCount(0)
    await expect(page.locator('.cell')).toHaveCount(0)
  })
})

test.describe('边端跨工位重定向', () => {
  // 每个工位都尝试打开另一个工位的路径，必须回到自己。
  // 这条覆盖的是边端最容易被误改的行为：为了"方便调试"把全部工位路由都注册上。
  const kinds: Kind[] = ['winding', 'sorting', 'packaging', 'warehouse']

  for (const kind of kinds) {
    test(`${kind} 打开其它工位路径会回到本页`, async ({ page }) => {
      const foreign = kinds.find((k) => k !== kind)!
      await page.goto(`${EDGES[kind]}/station/${foreign}`)
      await expect(page).toHaveURL(new RegExp(OWN_PATH[kind].replace(/\//g, '\\/') + '$'))
      await expect(page.locator('.nameplate-sub')).toBeVisible({ timeout: 10000 })

      const ownTitle = {
        winding: '卷绕工位',
        sorting: '外检工位',
        packaging: '包装工位',
        warehouse: '仓库工位',
      }[kind]
      await expect(page.getByRole('heading', { name: ownTitle })).toBeVisible()
    })
  }
})

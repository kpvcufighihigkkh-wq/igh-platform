import { test, expect, type Page } from '@playwright/test'

// 管理端各业务页的页面级端到端测试。
//
// 前置：
//   docker compose up -d postgres                   本机 5434，库 igh_platform
//   中心已在 8101 常驻（或用 E2E_CENTER=1 让 Playwright 代管）
//   首次启动时中心会写入种子数据（production_lines 为空才执行）
//
// 与 app.spec.ts 的分工：那个文件覆盖登录/看板/系统设置等既有链路，
// 这里逐页确认管理端 12 个业务页面都能打开、核心元素都在。
//
// 关键约束：**只读**。
// 共享开发库上的结批、删除、确认、解决、入库、保存、执行都会留下副作用，
// 既可能让下一次运行结果不同，也可能破坏 app.spec.ts 对绑定/统计的断言。
// 所以这里只做导航、切 tab、点库位查看详情这类不写库的动作。

async function login(page: Page) {
  await page.goto('/login')
  await page.locator('input').nth(0).waitFor({ timeout: 10000 })
  await page.locator('input').nth(0).fill('admin')
  await page.locator('input').nth(1).fill('admin123')
  await page.locator('button:has-text("登录")').click()
  await page.waitForURL('**/admin/dashboard', { timeout: 10000 })
}

// 进页面并确认 Layout 的标题：标题来自路由名，能证明页面对得上
async function open(page: Page, path: string, title: string | RegExp) {
  await login(page)
  await page.goto(path)
  await expect(page.locator('.page-title')).toHaveText(title, { timeout: 10000 })
}

// Naive UI 的 tab 不带 role="tab"（渲染成 .n-tabs-tab 的普通 div），
// 只能用类名 + 文本定位；用角色选择器会一直等到超时。
async function switchTab(page: Page, name: string) {
  await page.locator('.n-tabs-tab', { hasText: name }).first().click()
}

// n-select 的占位符不是 input 的 placeholder 属性，而是单独的 div；
// getByPlaceholder 对纯展示型下拉永远匹配不到。
function selectPlaceholder(page: Page, text: string) {
  return page.locator('.n-base-selection-placeholder').filter({ hasText: text })
}

async function token(page: Page) {
  const t = await page.evaluate(() => localStorage.getItem('token'))
  if (!t) throw new Error('登录后 localStorage 里没有 token')
  return t
}

test.describe('管理端：生产管理', () => {
  test('批次 / 落纱 / 产线监控三个 tab', async ({ page }) => {
    await open(page, '/admin/production', '生产管理')

    // 默认在批次管理，种子里的首个批次必须能直接看到
    await expect(page.locator('.n-tabs-tab').filter({ hasText: '批次管理' })).toBeVisible()
    await expect(page.getByText('HX-2026-001')).toBeVisible({ timeout: 10000 })
    await expect(page.getByText(/来源:\s*手动/)).toBeVisible()
    await expect(page.getByRole('button', { name: '新建批次' })).toBeVisible()

    await switchTab(page, '落纱记录')
    for (const h of ['卷绕机', '落纱号', '丝饼数']) {
      await expect(page.getByRole('columnheader', { name: h })).toBeVisible()
    }

    await switchTab(page, '产线监控')
    await expect(page.getByText(/选择产线/)).toBeVisible()
    // 设备台账种子的第一台卷绕机，产线 L01
    await expect(page.getByText('卷绕机L01-1A')).toBeVisible({ timeout: 10000 })
    await expect(page.getByText('运行中').first()).toBeVisible()
  })
})

test.describe('管理端：质量管理', () => {
  test('追溯 / 等级 / 缺陷 / 称重四个 tab', async ({ page }) => {
    await open(page, '/admin/quality', '质量管理')

    // 默认丝饼追溯：种子 96 条丝饼
    for (const h of ['分拣等级', '最终等级', '状态']) {
      await expect(page.getByRole('columnheader', { name: h })).toBeVisible()
    }

    await switchTab(page, '等级配置')
    await expect(page.getByText('特等品')).toBeVisible({ timeout: 10000 })

    // 中心种子不写 defects（只有边端 SeedSimulation 有），
    // 因此这里只验证 tab 切换后表头渲染，不断言行数或具体缺陷名。
    await switchTab(page, '缺陷定义')
    await expect(page.getByRole('columnheader', { name: '自动等级' })).toBeVisible()

    await switchTab(page, '称重规则')
    await expect(page.getByRole('button', { name: '新增规则' })).toBeVisible()
  })
})

test.describe('管理端：订单管理', () => {
  test('拣选 / 打包 / 托盘列表', async ({ page }) => {
    await open(page, '/admin/orders', '订单管理')

    await expect(page.locator('.n-tabs-tab').filter({ hasText: '拣选订单' })).toBeVisible()
    await expect(page.getByRole('button', { name: '新建拣选单' })).toBeVisible()

    await switchTab(page, '打包订单')
    await expect(page.getByRole('button', { name: '新建打包单' })).toBeVisible()

    await switchTab(page, '托盘列表')
    await expect(page.getByRole('columnheader', { name: '托盘号' })).toBeVisible()
    await expect(page.getByText('PLT-001')).toBeVisible({ timeout: 10000 })
    // 种子 pallets 的 erp_synced 全为 false
    await expect(page.getByText('未同步').first()).toBeVisible()
  })
})

test.describe('管理端：仓库管理', () => {
  test('库位等轴测图与库位详情', async ({ page }) => {
    await open(page, '/admin/warehouse', '仓库管理')

    // 首个仓库自动选中：WH-A 5 行 × 10 列 × 3 层
    await expect(page.getByText(/\d+行 × \d+列 × \d+层/)).toBeVisible({ timeout: 10000 })
    await expect(page.getByText(/空闲:\s*\d+/)).toBeVisible()
    await expect(page.getByText(/占用:\s*\d+/)).toBeVisible()
    await expect(page.locator('.iso-svg')).toBeVisible()

    for (const l of ['空闲', '占用', '预留', '禁用']) {
      await expect(page.locator('.legend').getByText(l, { exact: true })).toBeVisible()
    }

    // 点任意一个顶面。用 dispatchEvent 而不是 click：
    // 等轴测多边形是平行四边形，Playwright 默认点的包围盒中心可能落在形状外，
    // 会被判为"点到别的元素上"。这里只验证点击处理链路，不验证命中测试。
    await page.locator('.tf').first().dispatchEvent('click')

    await expect(page.getByText('库位详情')).toBeVisible({ timeout: 5000 })
    await expect(page.getByText(/位置:\s*\d+-\d+-\d+/)).toBeVisible()
  })
})

test.describe('管理端：维保管理', () => {
  test('台账 / 计划 / 记录三个 tab', async ({ page }) => {
    await open(page, '/admin/maintenance', '维保管理')

    await expect(page.getByText('WDC-L01-1A')).toBeVisible({ timeout: 10000 })
    await expect(page.getByText('卷绕机L01-1A')).toBeVisible()

    await switchTab(page, '保养计划')
    await expect(page.getByText('月度润滑保养')).toBeVisible({ timeout: 10000 })

    await switchTab(page, '保养记录')
    await expect(page.getByRole('button', { name: '录入记录' })).toBeVisible()
  })
})

test.describe('管理端：异常管理', () => {
  test('告警列表与筛选', async ({ page }) => {
    await open(page, '/admin/alarms', '异常管理')

    await expect(page.getByText('L01产线温度过高')).toBeVisible({ timeout: 10000 })
    await expect(page.getByText('堆垛机A通信中断')).toBeVisible()
    // 用占位符定位筛选框：表头里也有"状态/级别"，按文本会撞上
    await expect(selectPlaceholder(page, '状态')).toHaveCount(1)
    await expect(selectPlaceholder(page, '级别')).toHaveCount(1)
    await expect(page.getByText('已确认').first()).toBeVisible()
  })
})

test.describe('管理端：全链追溯', () => {
  test('空态 / 切换模式 / 查无此编码', async ({ page }) => {
    // Layout 的标题表里没有登记 AdminTrace，页头会退化成"IGH 管理后台"。
    // 两种都接受：补上登记后这条用例不需要改。
    await open(page, '/admin/trace', /全链追溯|IGH 管理后台/)
    await expect(page.locator('.n-card-header__main')).toHaveText('全链追溯')
    await expect(page.getByText('扫描或输入编码后查询')).toBeVisible()

    const input = page.getByPlaceholder('扫丝锭标签或输入编码')
    await expect(input).toBeVisible({ timeout: 10000 })

    // radio 的 input 被 label 覆盖，点 label 文本才符合真人操作
    await page.getByText('按栈板编码', { exact: true }).click()
    const palletInput = page.getByPlaceholder('扫栈板标签或输入编码')
    await expect(palletInput).toBeVisible()

    // 404 分支：编码不存在与系统故障必须给出不同提示
    await palletInput.fill('NOT-EXIST')
    await palletInput.press('Enter')
    await expect(page.getByText(/查无此编码/)).toBeVisible({ timeout: 10000 })
  })

  test('用接口取到的真实编码能查到链路', async ({ page }) => {
    await open(page, '/admin/trace', /全链追溯|IGH 管理后台/)
    await expect(page.getByText('扫描或输入编码后查询')).toBeVisible({ timeout: 10000 })

    // 编码里含落筒时间，不能写死。从接口取一条真实存在的丝锭。
    const t = await token(page)
    const res = await page.request.get('/api/v1/bobbins?page=1&page_size=1', {
      headers: { Authorization: `Bearer ${t}` },
    })
    expect(res.ok(), '取丝锭编码').toBeTruthy()
    const body: any = await res.json()
    const code: string = body?.data?.items?.[0]?.code
    expect(code, '种子库里应至少有一条丝锭').toBeTruthy()

    const input = page.getByPlaceholder('扫丝锭标签或输入编码')
    await input.fill(code)
    await input.press('Enter')

    // 三段描述区标题：丝锭 / 落筒 / 批次
    for (const section of ['丝锭', '落筒', '批次']) {
      await expect(page.getByText(section, { exact: true })).toBeVisible({ timeout: 10000 })
    }
    await expect(page.getByText(code, { exact: true }).first()).toBeVisible()
  })
})

test.describe('管理端：设备管理', () => {
  test('筛选与设备列表', async ({ page }) => {
    await open(page, '/admin/devices', '设备管理')

    await expect(page.getByRole('button', { name: '新增设备' })).toBeVisible()
    for (const p of ['全部类型', '全部区域', '全部状态']) {
      await expect(selectPlaceholder(page, p)).toHaveCount(1)
    }
    // 该页读 /devices（后端复用 Equipment 模型）
    await expect(page.getByText('WDC-L01-1A')).toBeVisible({ timeout: 10000 })
    await expect(page.getByText('卷绕机L01-1A')).toBeVisible()
  })
})

test.describe('管理端：产线配置', () => {
  test('选中卷绕线后显示 PLC 绑定与卷绕机', async ({ page }) => {
    await open(page, '/admin/line-config', '产线配置')

    await expect(page.getByRole('button', { name: '新增产线' })).toBeVisible()
    await expect(page.getByText('请选择左侧产线')).toBeVisible({ timeout: 10000 })

    await page.getByText('卷绕线01', { exact: true }).click()
    await expect(page.getByText('基本信息')).toBeVisible()
    await expect(page.getByText('PLC 绑定')).toBeVisible()
    await expect(page.getByText('卷绕机列表')).toBeVisible()
    await expect(page.getByText('WDC-L01-1A')).toBeVisible({ timeout: 10000 })
    // protocol_config.db_block = 100
    await expect(page.getByText(/DB:100/)).toBeVisible()
  })
})

test.describe('管理端：现场配置', () => {
  test('左栏节点列表与右栏编辑器', async ({ page }) => {
    await open(page, '/admin/site-config', '现场配置')

    await expect(page.locator('.list-title')).toHaveText('边端节点')

    // 是否有节点取决于是否有真实边端注册到该中心，两种状态都要能通过：
    // 没有节点时显示空态；有节点时显示编辑器。
    const empty = page.getByText('请选择左侧边端节点')
    const editor = page.getByText(/现场配置 ·/)
    await expect(empty.or(editor).first()).toBeVisible({ timeout: 10000 })

    if (await editor.isVisible()) {
      await expect(page.locator('.n-tabs-tab').filter({ hasText: 'PLC 点表' })).toBeVisible()
      await expect(page.locator('.n-tabs-tab').filter({ hasText: '装载位置查表' })).toBeVisible()
      await expect(page.locator('.n-tabs-tab').filter({ hasText: '外检锭位映射' })).toBeVisible()
      await expect(page.getByRole('button', { name: '仅校验' })).toBeVisible()
      await expect(page.getByRole('button', { name: '保存并下发' })).toBeVisible()
      // 下发不等于生效，这句提示不能丢
      await expect(page.getByText(/不会自动生效/)).toBeVisible()
    }
  })
})

test.describe('管理端：载具管理', () => {
  test('筛选与载具列表', async ({ page }) => {
    await open(page, '/admin/vehicles', '载具管理')

    await expect(page.getByRole('button', { name: '新增载具' })).toBeVisible()
    for (const p of ['全部类型', '全部状态']) {
      await expect(selectPlaceholder(page, p)).toHaveCount(1)
    }
    await expect(page.getByText('TC-101')).toBeVisible({ timeout: 10000 })
    await expect(page.getByText('丝车101')).toBeVisible()
  })
})

test.describe('管理端：ERP 对接', () => {
  test('按模块开关状态校验页面', async ({ page }) => {
    await login(page)
    await page.goto('/admin/dashboard')
    await expect(page.locator('.page-title')).toHaveText('管理总览')

    // 在应用内切到 ERP 页：模块关闭时左侧菜单项是禁用的，点不动，
    // 用 history 模拟一次路由跳转。Layout 不重挂，与真人点菜单等价。
    //
    // 不能直接 goto：整页加载时 Layout 的 onMounted 会请求 /admin/modules，
    // 该请求成功会把 http 拦截器里的 moduleDisabled 清空，
    // 于是"模块未启用"提示只闪一下甚至不出现（见遗留风险）。
    await page.evaluate(() => {
      history.pushState({}, '', '/admin/erp')
      dispatchEvent(new PopStateEvent('popstate'))
    })
    await expect(page.locator('.page-title')).toHaveText('ERP对接')

    // 分支依据取自接口而不是猜测，避免"为了测通去改配置"——
    // 该配置的 push_only 目标是生产库，本测试不允许触碰。
    const t = await token(page)
    const res = await page.request.get('/api/v1/admin/modules', {
      headers: { Authorization: `Bearer ${t}` },
    })
    const modules: any = (await res.json())?.data || {}
    const erpEnabled = modules.ERP === true

    // KPI 三块无论在哪种状态下都渲染（未启用时值为 0）
    for (const k of ['队列总数', '待处理', '失败']) {
      await expect(page.getByText(k, { exact: true })).toBeVisible()
    }

    if (erpEnabled) {
      await expect(page.getByText('同步队列')).toBeVisible()
    } else {
      await expect(page.getByText(/模块未启用: erp/)).toBeVisible({ timeout: 10000 })
      await expect(page.getByText('同步队列')).toBeVisible()
    }
  })
})

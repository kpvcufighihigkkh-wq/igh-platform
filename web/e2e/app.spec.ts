import { test, expect, Page } from '@playwright/test'

const BASE = 'http://localhost:3000'

async function login(page: Page) {
  await page.goto(BASE + '/login')
  await page.locator('input').nth(0).waitFor({ timeout: 10000 })
  await page.locator('input').nth(0).fill('admin')
  await page.locator('input').nth(1).fill('admin123')
  await page.locator('button:has-text("登录")').click()
  await page.waitForURL('**/admin/dashboard', { timeout: 10000 })
}

test.describe('IGH Platform v2', () => {
  test('root redirects to board (no station match)', async ({ page }) => {
    await page.goto(BASE + '/')
    await page.waitForURL('**/board/overview', { timeout: 10000 })
    await expect(page.locator('text=生产看板')).toBeVisible()
  })

  test('board overview shows KPI and charts', async ({ page }) => {
    await page.goto(BASE + '/board/overview')
    await expect(page.locator('text=今日落纱')).toBeVisible({ timeout: 5000 })
    await expect(page.locator('canvas').first()).toBeVisible({ timeout: 8000 })
  })

  test('board warehouse shows grid', async ({ page }) => {
    await page.goto(BASE + '/board/warehouse')
    await expect(page.locator('text=仓库实时状态')).toBeVisible()
    await expect(page.locator('.iso-svg').first()).toBeVisible({ timeout: 5000 })
  })

  test('board production shows lines', async ({ page }) => {
    await page.goto(BASE + '/board/production')
    await expect(page.locator('text=产线实时状态')).toBeVisible()
    await expect(page.locator('text=卷绕线01')).toBeVisible({ timeout: 5000 })
  })

  test('station winding page', async ({ page }) => {
    await page.goto(BASE + '/station/winding')
    await expect(page.getByRole('heading', { name: '卷绕工位' })).toBeVisible()
    await expect(page.getByRole('heading', { name: '当前批次' })).toBeVisible({ timeout: 5000 })
  })

  test('station sorting page', async ({ page }) => {
    await page.goto(BASE + '/station/sorting')
    await expect(page.getByRole('heading', { name: '外检工位' })).toBeVisible()
    // 判级区是这一版的核心：扫码定位 + 大按钮等级 + 多选缺陷
    await expect(page.getByRole('heading', { name: '判级' })).toBeVisible({ timeout: 5000 })
    await expect(page.getByPlaceholder('扫描丝锭标签')).toBeVisible()
  })

  test('station packaging page', async ({ page }) => {
    await page.goto(BASE + '/station/packaging')
    await expect(page.getByRole('heading', { name: '包装工位' })).toBeVisible()
    await expect(page.getByRole('heading', { name: '当前栈板' })).toBeVisible({ timeout: 5000 })
  })

  test('station warehouse page', async ({ page }) => {
    await page.goto(BASE + '/station/warehouse')
    await expect(page.getByRole('heading', { name: '仓库工位' })).toBeVisible()
    await expect(page.getByText('库位状态')).toBeVisible({ timeout: 5000 })

    // 占用清单直接来自 /slots，种子 WH-A 必然有占用位：
    // 断言表头而不是具体行数，避免库位变动让测试失效。
    // Naive UI 的 tab 不暴露 role=tab，按管理端既有写法用 .n-tabs-tab 定位。
    await page.locator('.n-tabs-tab').filter({ hasText: '当前占用' }).click()
    await expect(page.getByRole('columnheader', { name: '最近变动' })).toBeVisible({ timeout: 5000 })

    // 出入库记录只来自 center 的 edge_events。当前实例可能是未升级的中心（404）
    // 或已升级但无事件（空列表），两种都必须给出明确状态，不能一片空白。
    await page.locator('.n-tabs-tab').filter({ hasText: '出入库记录' }).click()
    await expect(page.getByText(/来源：边端 PLC 触发的 warehouse_in/)).toBeVisible()
    await expect(page.getByText(/暂无出入库记录|当前节点未提供出入库记录接口/)).toBeVisible({ timeout: 5000 })
  })

  test('login and admin dashboard', async ({ page }) => {
    await login(page)
    await expect(page.locator('text=今日落纱')).toBeVisible()
  })

  test('admin settings page', async ({ page }) => {
    await login(page)
    await page.click('text=系统设置')
    await expect(page.locator('text=工位绑定')).toBeVisible()
    await expect(page.locator('text=192.168.1.101')).toBeVisible({ timeout: 5000 })
  })

  test('admin statistics with charts', async ({ page }) => {
    await login(page)
    await page.click('text=统计分析')
    await expect(page.locator('canvas').first()).toBeVisible({ timeout: 8000 })
  })
})

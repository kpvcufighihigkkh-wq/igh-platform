import { ref } from 'vue'
import http from '../api/http'

const token = ref(localStorage.getItem('token') || '')
const showLogin = ref(false)
const userName = ref(localStorage.getItem('userName') || '')
let pendingAction: (() => void) | null = null

// 边端二进制会注入 window.__IGH_EDGE__，且边端 API 本身不鉴权、也没有
// /api/v1/auth/login。若仍按中心逻辑弹登录框，现场手动入库/出库与补打
// 标签会被永久挡住（登录请求在边端固定 404，永远登不上）。
const isEdge = typeof window !== 'undefined' && !!(window as unknown as { __IGH_EDGE__?: unknown }).__IGH_EDGE__

export function useAuth() {
  function isLoggedIn() { return !!token.value }

  function requireAuth(action: () => void) {
    if (isEdge || token.value) { action(); return }
    pendingAction = action
    showLogin.value = true
  }

  async function doLogin(username: string, password: string): Promise<string | null> {
    try {
      const res: any = await http.post('/auth/login', { username, password })
      token.value = res.data.token
      userName.value = res.data.user?.name || username
      localStorage.setItem('token', res.data.token)
      localStorage.setItem('userName', userName.value)
      showLogin.value = false
      if (pendingAction) { pendingAction(); pendingAction = null }
      return null
    } catch {
      return '用户名或密码错误'
    }
  }

  function logout() {
    token.value = ''
    userName.value = ''
    localStorage.removeItem('token')
    localStorage.removeItem('userName')
  }

  return { token, userName, showLogin, isLoggedIn, requireAuth, doLogin, logout }
}

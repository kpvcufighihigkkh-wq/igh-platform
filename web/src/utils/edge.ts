// 运行环境判定：边端二进制会往 index.html 注入 window.__IGH_EDGE__，
// 中心托管页与 Vite 开发没有这个标记。
//
// 工位页面里的 /edge/plc/values、/edge/sync/status、/edge/config 都是
// 边端专属接口：从中心打开时恒 404。持续轮询它们只会把控制台刷满
// 404，而不是带来任何数据——所以轮询前先用这个常量短路。
export const isEdgeRuntime =
  typeof window !== 'undefined' &&
  !!(window as unknown as { __IGH_EDGE__?: unknown }).__IGH_EDGE__

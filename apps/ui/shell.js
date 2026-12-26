const desktop = typeof globalThis.window?.__TAURI__?.core?.invoke === 'function'
const bridge = desktop ? await import('./shells/desktop.js')
  : typeof globalThis.acquireVsCodeApi === 'function' ? await import('./shells/vscode.js')
  : await import('./shells/local.js')
export default bridge.default

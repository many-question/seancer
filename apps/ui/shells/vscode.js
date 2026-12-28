import {t} from '../i18n.js'

const host = acquireVsCodeApi()
const pending = new Map()
let sequence = 0

function call(type, args, signal, receive, opened) {
  return new Promise((resolve, reject)=>{
    const id = ++sequence
    function finish(error, value) {
      pending.delete(id)
      signal?.removeEventListener('abort', abort)
      if (error) reject(error)
      else resolve(value)
    }
    function abort() {
      host.postMessage({type:'stream-cancel', id})
      finish(new DOMException('Canceled', 'AbortError'))
    }
    if (signal?.aborted) return finish(new DOMException('Canceled', 'AbortError'))
    pending.set(id, {receive, opened, finish})
    signal?.addEventListener('abort', abort, {once:true})
    host.postMessage({type, id, ...args})
  })
}

window.addEventListener('message', ({data})=>{
  const request = pending.get(data.id)
  if (!request) return
  switch (data.type) {
    case 'stream-open': request.opened?.(); break
    case 'stream-row': request.receive(data.value); break
    case 'result': request.finish(null, data.value); break
    case 'error':
      request.finish(new Error(data.error==='unauthorized_ui'
        ? t('error.unauthorized_vscode') : data.error))
  }
})

export default {
  panel: true,
  api: (path, {method='GET', body, signal}={})=>call('api', {path, method, body}, signal),
  stream: (path, signal, receive, opened)=>call('stream-open', {path}, signal, receive, opened),
  download: (path, name)=>call('download', {path, name, label:t('saveOutput')}),
  openConfig: path=>call('open-config', {path}),
  confirm: message=>call('confirm', {message, label:t('confirm')}),
  copyText: text=>call('copy-text', {text})
}

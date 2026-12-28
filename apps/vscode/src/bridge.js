const fs = require('node:fs/promises')
const path = require('node:path')

async function configPath(file) {
  const name = path.basename(file)
  if (!path.isAbsolute(file) || file.split(/[\\/]/).includes('..') ||
      !['config.toml','.seancer.toml'].includes(name)) throw new Error('Invalid configuration path')
  if (name==='config.toml') {
    await fs.mkdir(path.dirname(file),{recursive:true})
    try { await fs.writeFile(file,'',{flag:'wx',mode:0o600}) }
    catch (e) { if (e.code!=='EEXIST') throw e }
  }
  if (!(await fs.stat(file)).isFile()) throw new Error('Expected a configuration file')
  return file
}

function createBridge(getBackend, host, post) {
  const active = new Map()
  let disposed = false
  async function handle(msg) {
    if (disposed) return
    const {id,type,path:route} = msg
    if (type==='stream-cancel') {
      active.get(id)?.abort()
      return
    }
    const controller = new AbortController()
    const {signal} = controller
    active.set(id,controller)
    function send(type,value) {
      if (!signal.aborted) post({type,id,value})
    }
    try {
      let value
      switch (type) {
        case 'api':
          value = await (await getBackend()).request(route,{method:msg.method,body:msg.body,signal})
          break
        case 'stream-open':
          await (await getBackend()).openStream(route,signal,()=>send('stream-open'),row=>send('stream-row',row))
          break
        case 'download': {
          const file = await host.save(path.basename(msg.name), msg.label)
          if (file && !signal.aborted) await (await getBackend()).downloadToFile(route,file,signal)
          break
        }
        case 'open-config': await host.open(await configPath(route)); break
        case 'confirm': value = await host.confirm(msg.message, msg.label); break
        case 'copy-text': await host.copy(msg.text); break
        default: throw new Error('Unsupported sidebar message')
      }
      send('result',value)
    } catch (e) {
      if (!signal.aborted) post({type:'error',id,error:e.message})
    } finally {
      active.delete(id)
    }
  }
  function dispose() {
    disposed = true
    for (const controller of active.values()) controller.abort()
    active.clear()
  }
  return {handle, dispose}
}

module.exports = {configPath, createBridge}

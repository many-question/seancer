import test from 'node:test'
import assert from 'node:assert/strict'
import * as fs from 'node:fs/promises'
import os from 'node:os'
import path from 'node:path'
import {configPath,createBridge} from '../src/bridge.js'

test('manifest and activity bar',async()=>{
  const manifest = JSON.parse(await fs.readFile(new URL('../package.json',import.meta.url)))
  assert.equal(manifest.name,'seancer-sidebar')
  assert.deepEqual(manifest.extensionKind,['workspace'])
  assert.equal(manifest.main,'./src/extension.js')
  assert.equal(manifest.dependencies,undefined)
  const c = manifest.contributes
  assert.equal(c.viewsContainers.activitybar[0].id,'seancer')
  assert.equal(c.views.seancer[0].id,'seancer.sidebar')
  assert.equal(c.views.seancer[0].type,'webview')
  assert.deepEqual(c.commands.map(c=>c.command),['seancer.focus','seancer.restart'])
  assert.equal(c.configuration.properties['seancer.binPath'].type,'string')
})

test('configuration path whitelist and creation',async t=>{
  const dir = await fs.mkdtemp(path.join(os.tmpdir(),'seancer-config-'))
  t.after(()=>fs.rm(dir,{recursive:true,force:true}))
  const user = path.join(dir,'new','config.toml')
  const project = path.join(dir,'.seancer.toml')
  for (const bad of ['config.toml',dir+'/../config.toml',path.join(dir,'other.toml'),project]) {
    await assert.rejects(configPath(bad))
  }
  await configPath(user)
  assert.equal(await fs.readFile(user,'utf8'),'')
  await fs.writeFile(user,'existing')
  await configPath(user)
  assert.equal(await fs.readFile(user,'utf8'),'existing')
  await fs.writeFile(project,'')
  assert.equal(await configPath(project),project)
})

test('webview and extension exchange requests, native actions and cancellation',async t=>{
  const dir=await fs.mkdtemp(path.join(os.tmpdir(),'seancer-bridge-'))
  const file=path.join(dir,'config.toml')
  t.after(()=>fs.rm(dir,{recursive:true,force:true}))
  const actions=[], signals=[]
  let receive
  const backend={
    request(route,{method,body,signal}) {
      if (route==='expired') throw new Error('unauthorized_ui')
      if (route==='error') throw new Error('invalid_config')
      if (route==='pending') return wait(signal)
      return {route,method,body}
    },
    openStream(route,signal,opened,row) {
      opened()
      row({route})
      return wait(signal)
    },
    downloadToFile(route,name){actions.push([route,name])}
  }
  function wait(signal) {
    signals.push(signal)
    return new Promise(resolve=>signal.addEventListener('abort',resolve,{once:true}))
  }
  const host={
    save:name=>path.join(dir,name),
    open:p=>actions.push(p),
    confirm:m=>m==='yes',
    copy:v=>actions.push(v)
  }
  const bridge=createBridge(()=>backend,host,data=>receive({data}))
  globalThis.window={addEventListener:(type,fn)=>{receive=fn}}
  globalThis.acquireVsCodeApi=()=>({postMessage:bridge.handle})
  const {default:shell}=await import('../../ui/shell.js')
  assert.equal(shell.panel,true)
  const options={method:'PUT',body:{live:false}}
  assert.deepEqual(await shell.api('preferences',options),{route:'preferences',...options})
  const {setLang}=await import('../../ui/i18n.js')
  setLang('zh')
  await assert.rejects(shell.api('expired'),/会话密钥失效/)
  setLang('en')
  await assert.rejects(shell.api('expired'),/session key expired/)
  await assert.rejects(shell.api('error'),/invalid_config/)
  assert.equal(await shell.confirm('yes'),true)
  assert.equal(await shell.confirm('no'),false)
  await shell.copyText('abc')
  await shell.openConfig(file)
  await shell.download('outputs/key','a.txt')
  assert.deepEqual(actions,['abc',file,['outputs/key',path.join(dir,'a.txt')]])
  const ac=new AbortController(), events=[]
  const stream=shell.stream('events',ac.signal,row=>events.push(row.route),()=>events.push('open'))
  const request=shell.api('pending',{signal:ac.signal})
  await new Promise(resolve=>setImmediate(resolve))
  ac.abort()
  await assert.rejects(stream,{name:'AbortError'})
  await assert.rejects(request,{name:'AbortError'})
  assert.deepEqual(events,['open','events'])
  assert.equal(signals.length,2)
  assert(signals.every(s=>s.aborted))
  const open=bridge.handle({id:99,type:'stream-open',path:'logs'})
  await new Promise(resolve=>setImmediate(resolve))
  assert(!signals.at(-1).aborted)
  bridge.dispose()
  await open
  assert(signals.at(-1).aborted)
})

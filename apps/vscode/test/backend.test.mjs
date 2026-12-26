import test from 'node:test'
import assert from 'node:assert/strict'
import {execFileSync} from 'node:child_process'
import {once} from 'node:events'
import * as fs from 'node:fs/promises'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import {start, executable, parseHandshake} from '../src/backend.js'

test('only accept loopback CLI handshakes', ()=>{
  const key = 'ab'.repeat(32)
  const origin = 'http://127.0.0.1:3210'
  assert.deepEqual(parseHandshake(JSON.stringify({origin,key,panel:false})), {origin,key})
  for (const invalid of ['https://example.org','http://localhost:1234',origin+'/','http://127.0.0.1:65536']) {
    assert.throws(()=>parseHandshake(JSON.stringify({origin:invalid,key})))
  }
  assert.throws(()=>parseHandshake(JSON.stringify({origin,key:'bad'})))
  assert.throws(()=>parseHandshake('bad'))
})

test('real seancer ui, streaming, downloads and EOF shutdown', {timeout:120000}, async t=>{
  const dir = await fs.mkdtemp(path.join(os.tmpdir(),'seancer-sidebar-'))
  const name = process.platform==='win32'?'seancer.exe':'seancer'
  const bin = path.join(dir,name)
  const env = {...process.env,CGO_ENABLED:'0',SEANCER_CONFIG:path.join(dir,'config.toml'),
    LOCALAPPDATA:path.join(dir,'state'),XDG_STATE_HOME:path.join(dir,'state')}
  let child
  let released
  const disconnected = new Promise(resolve=>{released=resolve})
  const server = http.createServer((req,res)=>{
    const url = new URL(req.url,'http://localhost')
    switch (url.pathname) {
      case '/v1/info': return res.end('{"instance_id":"id","user":"alice"}')
      case '/v1/events':
        if (!url.searchParams.has('after')) return res.end('{"last_seq":1}')
        if (url.searchParams.get('after')==='0') return res.end('{"last_seq":1,"items":[{"type":"x.ready","seq":1}]}')
        res.on('close',released)
        return
      case '/v1/tasks/tsk_one':
        return res.end(JSON.stringify({id:'tsk_one',kind:'echo',dir:'echo/tsk_one/',state:'succeeded',
          result:{outputs:{log:'echo/tsk_one/log',short:'echo/tsk_one/short'}}}))
      case '/v1/files/echo/tsk_one/log': return res.end('complete')
      case '/v1/files/echo/tsk_one/short':
        res.writeHead(200,{'Content-Length':100000})
        res.write(Buffer.alloc(32768))
        setTimeout(()=>res.destroy(),50)
        return
      default: res.writeHead(404);res.end()
    }
  })
  t.after(async()=>{
    if (child) await child.shutdown()
    server.close()
    server.closeAllConnections()
    await fs.rm(dir,{recursive:true,force:true})
  })
  server.listen(0,'127.0.0.1')
  await once(server,'listening')
  assert.equal(executable('',dir,{}),name)
  execFileSync('go',['build','-o',bin,'./cmd/seancer'],{
    cwd:new URL('../../../',import.meta.url),env:{...process.env,CGO_ENABLED:'0'}
  })
  assert.equal(executable('',dir,{}),bin)
  assert.equal(executable('',dir,{SEANCER_BIN:'env'}),'env')
  assert.equal(executable('setting',dir,{SEANCER_BIN:'env'}),'setting')
  child = await start(bin,{cwd:dir,env})
  assert.deepEqual(await child.request('overview'),{servers:[]})
  assert.equal((await child.request('preferences')).poll,'10')
  await assert.rejects(child.request('../'),/Invalid UI request/)
  await child.request('config/servers',{method:'PUT',body:{servers:[
    {name:'aa',url:'http://127.0.0.1:'+server.address().port,key:'example'}
  ]}})
  const file = path.join(dir,'saved')
  const route = 'tasks/aa/tsk_one/outputs/'
  await child.downloadToFile(route+'log',file)
  const before = await fs.readdir(dir)
  await assert.rejects(child.downloadToFile(route+'short',file))
  assert.equal(await fs.readFile(file,'utf8'),'complete')
  assert.deepEqual(await fs.readdir(dir),before)

  const ac = new AbortController()
  const sequence = []
  let ready
  const polling = new Promise(resolve=>{ready=resolve})
  server.on('request',req=>{if (req.url.includes('after=1')) ready()})
  let received
  const firstRow = new Promise(resolve=>{received=resolve})
  const stream = child.openStream('events?follow=1',ac.signal,()=>sequence.push('open'),row=>{
    sequence.push(row.type)
    received()
  })
  const aborted = assert.rejects(stream,{name:'AbortError'})
  await Promise.all([polling,firstRow])
  ac.abort()
  await aborted
  await disconnected
  assert.deepEqual(sequence,['open','x.ready'])
  assert.equal(await child.shutdown(),0)
  child = null
})

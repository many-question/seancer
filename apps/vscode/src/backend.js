const {spawn} = require('node:child_process')
const {randomUUID} = require('node:crypto')
const fs = require('node:fs')
const path = require('node:path')
const {createInterface} = require('node:readline')
const {pipeline} = require('node:stream/promises')

function executable(configured, dir, env=process.env) {
  const name = process.platform==='win32' ? 'seancer.exe' : 'seancer'
  const sibling = path.join(dir, name)
  return configured || env.SEANCER_BIN || (fs.existsSync(sibling) ? sibling : name)
}

function parseHandshake(line) {
  let info
  try { info = JSON.parse(line) } catch {}
  const port = typeof info?.origin==='string' && /^http:\/\/127\.0\.0\.1:([1-9]\d{0,4})$/.exec(info.origin)?.[1]
  if (!port || Number(port)>65535 || typeof info.key!=='string' || !/^[a-f0-9]{64}$/i.test(info.key)) {
    throw new Error('Invalid seancer ui handshake. Check the CLI version and config.toml.')
  }
  return {origin:info.origin, key:info.key}
}

async function start(bin, {cwd, env=process.env}={}) {
  const child = spawn(bin, ['ui','--listen','127.0.0.1:0','--exit-on-stdin-eof','--json'],
    {cwd, env, windowsHide:true, stdio:['pipe','pipe','ignore']})
  const closed = new Promise(resolve=>child.once('close', resolve))
  async function shutdown() {
    child.stdin.end()
    const timeout = setTimeout(()=>child.kill('SIGKILL'), 3000)
    try { return await closed } finally { clearTimeout(timeout) }
  }

  const lines = createInterface({input:child.stdout})
  let info, timeout
  try {
    const first = await new Promise((resolve,reject)=>{
      child.once('error',e=>reject(new Error('Cannot start seancer ui. Check seancer.binPath: '+e.message)))
      lines.once('line',resolve)
      lines.once('close',()=>reject(new Error('seancer ui exited before startup')))
      timeout = setTimeout(()=>reject(new Error('seancer ui startup timed out')),10000)
    })
    info = parseHandshake(first)
  } catch (error) {
    await shutdown()
    throw error
  } finally {
    clearTimeout(timeout)
    lines.close()
  }

  async function request(route, {method='GET',body,signal}={}) {
    const url = new URL(info.origin+'/api/'+route)
    if (url.origin!==info.origin || !url.pathname.startsWith('/api/') || !['GET','POST','PUT'].includes(method)) {
      throw new Error('Invalid UI request')
    }
    const res = await fetch(url, {method, body:JSON.stringify(body), signal, redirect:'error',
      headers:{'X-Seancer-Key':info.key,'Content-Type':'application/json'}})
    if (!res.ok) {
      const data = await res.json().catch(()=>({}))
      throw new Error(data.error_code || 'HTTP '+res.status)
    }
    return res
  }

  async function openStream(route, signal, opened, receive) {
    const res = await request(route,{signal})
    opened()
    let rest = ''
    for await (const chunk of res.body.pipeThrough(new TextDecoderStream())) {
      const rows = (rest+chunk).split('\n')
      rest = rows.pop()
      for (const row of rows) if (row) receive(JSON.parse(row))
    }
    if (rest.trim()) receive(JSON.parse(rest))
  }

  async function downloadToFile(route, file, signal) {
    const res = await request(route,{signal})
    const tmp = path.join(path.dirname(file),'.seancer-'+randomUUID())
    try {
      await pipeline(res.body, fs.createWriteStream(tmp,{flags:'wx',mode:0o600}), {signal})
      await fs.promises.rename(tmp,file)
    } finally {
      await fs.promises.rm(tmp,{force:true})
    }
  }

  return {
    request: async (route, options)=>(await request(route, options)).json(),
    openStream, downloadToFile, shutdown
  }
}

module.exports = {start, executable, parseHandshake}

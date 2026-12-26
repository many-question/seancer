export function http(origin, key) {
  async function request(path, {method='GET', body, signal}={}) {
    const res = await fetch(origin+'/api/' + path, {method, signal, body: JSON.stringify(body),
      headers: {'X-Seancer-Key':key, 'Content-Type':'application/json'}})
    if (!res.ok) {
      const error = await res.json().catch(()=>({}))
      if (res.status===401 && error.error_code==='unauthorized_ui') {
        throw new Error('本地 UI 服务已重启或会话密钥失效，请打开新地址')
      }
      throw new Error(error.error_code || 'HTTP ' + res.status)
    }
    return res
  }
  return {
    async api(path, options) { return (await request(path,options)).json() },
    async stream(path, signal, receive, opened) {
      const res = await request(path,{signal})
      opened?.()
      const reader = res.body.pipeThrough(new TextDecoderStream()).getReader()
      let rest = ''
      for (;;) {
        const {done,value} = await reader.read()
        if (done) return
        const lines = (rest+value).split('\n')
        rest = lines.pop()
        for (const line of lines) if (line) receive(JSON.parse(line))
      }
    },
    async download(path, name) {
      const a = document.createElement('a')
      a.href = URL.createObjectURL(await (await request(path)).blob())
      a.download = name
      a.click()
      setTimeout(()=>URL.revokeObjectURL(a.href),30000)
    }
  }
}

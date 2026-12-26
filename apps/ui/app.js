import shell from './shell.js'

const root = document.querySelector('#app')
const prefs = {live:true, poll:'10', scope:'关注', tail:'200', theme:'跟随系统'}
const enc = encodeURIComponent
const states = {running:'运行中', queued:'排队', failed:'失败', canceled:'已终止', succeeded:'已完成',
  online:'空闲在线', offline:'离线', instance_changed:'实例指纹变更'}
const errors = {preferences_save_failed:'显示偏好保存失败，请检查本机状态目录',
  unauthorized:'401 未授权，请检查凭证', invalid_credentials:'凭证不可用', offline:'网络或服务异常',
  invalid_config:'配置无效，请检查别名、地址和凭证。', in_use:'目录仍被活跃任务使用',
  unsafe_cleanup:'任务尚未结束或目录无效', log_unavailable:'日志暂不可用', unknown_output:'产物不可用'}
const stack = [dashboard]
let home = '看板', scope = prefs.scope, filter = '全部', controller, timer, noticeTimer
let nodes = [], events = [], connected = false
root.classList.toggle('panel', shell.panel)
let saving = Promise.resolve()
function save() {
  const body = {...prefs}
  saving = saving.then(()=>shell.api('preferences',{method:'PUT',body})).catch(report)
  document.documentElement.dataset.theme = prefs.theme
}
function el(tag, cls, ...children) {
  const e = document.createElement(tag)
  e.className = cls
  e.append(...children.filter(x=>x!=null))
  return e
}
const box = (cls,...c)=>el('div',cls,...c)
const hint = text=>el('span','muted',text)
const empty = text=>box('empty',text)
const dot = state=>el('i','dot '+state)
const badge = text=>el('small','badge',text)
const title = (text,...c)=>box('line',el('h2','',text),...c)
const pretty = v=>el('pre','',JSON.stringify(v,null,2))
const section = (...c)=>el('section','',...c)
function bytes(n) {
  if(n==null)return '—'
  const units=['B','KB','MB','GB','TB']
  let i=0
  while(n>=1024 && i<units.length-1){n/=1024;i++}
  return n.toFixed(i?1:0)+' '+units[i]
}
const duration = s=>s<60?Number(s.toFixed(2))+' s':s<3600?(s/60).toFixed(1)+' min':(s/3600).toFixed(1)+' h'
const active = t=>['running','queued'].includes(t.state)
const campaign = t=>t.labels?.campaign
const nodePath = name=>'servers/'+enc(name)
const taskPath = h=>'tasks/'+h.split('/').map(enc).join('/')
function notify(text) {
  const n = document.querySelector('#notice')
  n.textContent = text
  clearTimeout(noticeTimer)
  noticeTimer = setTimeout(()=>n.textContent='',4500)
}
function report(e) { if(e.name!=='AbortError') notify(errors[e.message] || e.message) }
function button(label, fn, cls='') {
  const b = el('button',cls,...[label].flat())
  b.type = 'button'
  b.onclick = async ()=>{
    b.disabled = true
    try { await fn() } catch(e) { report(e) } finally { b.disabled = false }
  }
  return b
}
function tabs(items, selected, fn) {
  return box('tabs',...items.map(v=>button(v,()=>fn(v),v===selected?'selected':'')))
}
function go(page) { stack.push(page); window.scrollTo(0,0); render() }
function back() { stack.pop(); render() }
function header(label,...actions) {
  return el('header','',button('← 返回',back),el('strong','grow',label),...actions)
}
async function render() {
  controller?.abort()
  clearTimeout(timer)
  controller = new AbortController()
  const {signal} = controller
  root.replaceChildren(empty('正在加载…'))
  try { await stack.at(-1)(signal) }
  catch(e) { if(!signal.aborted) root.replaceChildren(stack.length>1?header('Seancer'):el('h1','','Seancer'),
    empty(errors[e.message]||e.message),button('重试',render)) }
}
function remember(list) {
  const map = new Map()
  for (const e of [...list,...events]) map.set(JSON.stringify([e.server,e.seq,!!e.gap]),e)
  events = [...map.values()].sort((a,b)=>(b.time||'').localeCompare(a.time||'')).slice(0,300)
}
function status(n) {
  if(n.status!=='online') return states[n.status]
  return [n.running && n.running+' 运行', n.queued && n.queued+' 排队'].filter(Boolean).join(' · ') || states.online
}
function tasks(rows) {
  return box('card list',...rows.map(t=>button([dot(t.state),box('grow',box('inline',el('b','',t.kind),
    t.mode==='service'?badge('svc'):null),hint([t.handle.split('/')[0],campaign(t)].filter(Boolean).join(' · '))),
    hint(states[t.state])],()=>openTask(t.handle),'row')),rows.length?null:empty('暂无任务'))
}
function eventList(all=false) {
  const list = all?events.filter(e=>!e.gap && (filter==='全部'||(filter==='状态'?e.type==='task.state':e.type.startsWith('x.')))):
    events.filter(e=>!e.gap).slice(0,4)
  return box('list card',...list.map(e=>button([box('grow',el('b','',e.type==='task.state'?'任务'+(states[e.data?.to]||'状态更新'):e.type),
    hint(e.server)),hint(new Date(e.time).toLocaleTimeString('zh-CN',{hour:'2-digit',minute:'2-digit'}))],
    ()=>e.task?openTask(e.server+'/'+e.task):notify(JSON.stringify(e.data)),'row')),list.length?null:empty('暂无事件'))
}
function summary() {
  const online=nodes.filter(n=>n.status==='online')
  const pending=nodes.filter(n=>n.status==='instance_changed').length
  const rows=online.flatMap(n=>n.tasks), busy=rows.filter(active)
  const now=Date.now()
  const recent=rows.filter(t=>{
    const age=now-Date.parse(t.ended_at)
    return age>=0 && age<86400000
  })
  const sum=(list,value)=>list.reduce((total,item)=>total+(value(item)??0),0)
  const running=busy.filter(t=>t.state==='running').length
  const peak=rows.reduce((max,t)=>Math.max(max,t.usage.peak_memory_mb??0),0)
  const measured=online.filter(n=>n.usage)
  const storage=key=>sum(measured,n=>n.usage.storage[key])
  const used=storage('used_bytes'), quota=storage('quota_bytes')
  const bar=el('progress','')
  bar.max=quota||1;bar.value=used
  const costs=new Map()
  for(const n of measured){
    const unit=n.info.price.unit||'未标币种', cost=n.usage.cost
    costs.set(unit,(costs.get(unit)||0)+cost.compute+cost.storage)
  }
  const metric=(label,value,note,...extra)=>box('card metric',hint(label),el('strong','',value),hint(note),...extra)
  const grid=box('metrics',
    metric('可用节点',online.length+' / '+nodes.length,(nodes.length-online.length-pending)+' 离线 · '+pending+' 待确认'),
    metric('进行中',busy.length,running+' 运行 · '+(busy.length-running)+' 排队 · '+busy.filter(t=>t.mode==='service').length+' 常驻'),
    metric('已完成',recent.filter(t=>t.state==='succeeded').length,'近 24 小时'),
    metric('失败',recent.filter(t=>t.state==='failed').length,'近 24 小时'),
    metric('活跃任务 CPU',sum(busy,t=>t.resources.cpu)+' 核','累计 CPU 时间 '+duration(sum(rows,t=>t.usage.cpu_s))),
    metric('活跃任务申请内存',bytes(sum(busy,t=>t.resources.memory_mb)*1048576),'单任务最高峰值 '+(peak?bytes(peak*1048576):'—')),
    metric('累计机时',duration(sum(rows,t=>t.usage.run_s)),'所有在线节点的任务'),
    metric('本周期成本',[...costs].map(([unit,n])=>n.toFixed(2)+' '+unit).join(' · ')||'—','计算与存储费用'))
  const disk=metric('总存储消耗',measured.length?bytes(used)+' / '+bytes(quota):'—',
    measured.length?'data '+bytes(storage('data_bytes'))+' · tasks '+bytes(storage('tasks_bytes')):'暂无用量数据',quota?bar:null)
  disk.classList.add('wide')
  grid.append(disk)
  root.append(section(grid))
  if(measured.length<online.length)root.append(hint('部分节点未返回用量，存储与成本仅统计已返回的节点。'))
  root.append(section(title('节点资源分布'),box('card list',...nodes.map(n=>button([
    dot(n.status),box('grow',el('b','',n.name),hint(status(n))),hint(bytes(n.usage?.storage.used_bytes)),'›'
  ],()=>go(signal=>node(signal,n.name)),'row')))))
}
function drawDashboard() {
  const live = button([dot(prefs.live?(connected?'online':'queued'):'offline'),'Live'],()=>{
    prefs.live=!prefs.live;save();render()
  },'inline')
  live.title = prefs.live?(connected?'实时推流已连接':'正在连接或回退轮询'):'实时推流已关闭'
  root.replaceChildren(el('header','',el('h1','grow',el('span','mark','S'),'Seancer'),live,button('设置',()=>go(settings))))
  if(!nodes.length) {
    root.append(box('welcome',el('h2','','尚无启用的节点'),hint('添加服务器，或在设置中启用已有节点。'),
      button('添加服务器',()=>go(signal=>settings(signal,true)),'primary')))
    return
  }
  root.append(tabs(['看板','汇总'],home,v=>{home=v;drawDashboard()}))
  if(home==='汇总')return summary()
  const list = nodes.flatMap(n=>n.tasks).filter(t=>scope==='全部'||active(t)||t.state==='failed'||t.verdict==='fail')
    .sort((a,b)=>Number(active(b))-Number(active(a))||b.created_at.localeCompare(a.created_at))
  root.append(section(title('节点'),box('nodes',...nodes.map(n=>button([box('inline',dot(n.status),el('b','',n.name)),hint(status(n))],
    ()=>go(signal=>node(signal,n.name)),'card node')))),
    box('columns',section(title('任务',tabs(['关注','全部'],scope,v=>{scope=v;drawDashboard()})),tasks(list)),
      section(title('主要事件',button('全部 ›',()=>go(allEvents))),eventList())))
}
async function observe(signal,draw) {
  connected=false
  let pending=false
  async function update() {
    if(pending||signal.aborted)return
    pending=true
    try {
      const data = await shell.api('overview',{signal})
      if(signal.aborted)return
      nodes=data.servers
      remember(nodes.flatMap(n=>n.events||[]))
      draw()
    } finally { pending=false }
  }
  await update()
  if(!nodes.length||signal.aborted)return
  async function follow() {
    try {
      await shell.stream('events?follow=1',signal,e=>{
        if(signal.aborted)return
        connected=true
        const known=events.some(x=>x.server===e.server&&x.seq===e.seq&&!!x.gap===!!e.gap)
        remember([e]);draw()
        if(!known&&e.type==='task.state')update().catch(report)
      },()=>{if(!signal.aborted){connected=true;draw()}})
    } catch(e) { report(e) }
    if(!signal.aborted){connected=false;draw()}
  }
  if(prefs.live)follow()
  async function poll() {
    if(signal.aborted||!Number(prefs.poll))return
    timer=setTimeout(async()=>{
      try { await update() } catch(e){report(e)}
      if(prefs.live&&!connected&&!signal.aborted)follow()
      poll()
    },Number(prefs.poll)*1000)
  }
  poll()
}
function dashboard(signal){return observe(signal,drawDashboard)}
function allEvents(signal) {
  function draw() {
    root.replaceChildren(header('全部事件'),title('事件',tabs(['全部','x.*','状态'],filter,v=>{filter=v;draw()})))
    if(events.some(e=>e.gap))root.append(box('warning','部分历史事件已过期',button('重新同步',()=>{events=[];render()})))
    root.append(eventList(true))
  }
  return observe(signal,draw)
}
function facts(fields) {
  return box('card facts',...Object.entries(fields).flatMap(([key,v])=>[hint(key),box('',v??'—')]))
}
function accept(name) {
  return button('接受新实例',async()=>{
    const msg='确认已核对 '+name+' 的新实例指纹？'
    if(!await (shell.confirm ? shell.confirm(msg) : window.confirm(msg)))return
    await shell.api(nodePath(name)+'/accept',{method:'POST'})
    events=[];render()
  },'primary')
}
async function node(signal,name) {
  const n=await shell.api(nodePath(name),{signal})
  if(signal.aborted)return
  root.replaceChildren(header(name),facts({'地址':n.url,...(n.relay_via?{'中转入口':'经 '+n.relay_via+' 中转'}:{}),'实例指纹':n.info.instance_id||'—','状态':errors[n.error_code]||status(n)}))
  if(n.status==='instance_changed')root.append(box('warning','实例指纹已变更，请核对',accept(name)))
  const st=n.usage?.storage
  if(st) {
    const bars=box('card pad')
    for(const k of ['data','tasks']){
      const p=el('progress','');p.max=st.quota_bytes||1;p.value=st[k+'_bytes']
      bars.append(box('line',k,hint(bytes(p.value)+' / '+bytes(st.quota_bytes))),p)
    }
    root.append(section(title('存储'),bars))
  }
  if(n.status==='online')root.append(section(title('工具与类型'),facts({'工具':n.info.resources?.map(t=>t.name+' '+t.version).join(' · ')||'—',
    'Kinds':n.kinds?.map(t=>t.kind).join(' · ')||'—'})),section(title('任务'),tasks(n.tasks)))
}
function placement(content,{explain:p,retry={}}) {
  content.append(hint('记录本机提交时的节点路由决策、候选报价评估与重试链。'))
  if(!p)return content.append(empty('该任务非本机提交，无本地调度决策记录。'))
  const strategy={cheapest_available:'最低可用成本',priority:'优先级顺序'}[p.strategy]||p.strategy
  const r=p.resources
  const fields={'目标节点':p.server,'路由策略':strategy,'调度原因':p.reason}
  if(p.pinned_by)fields['固定约束']=p.pinned_by
  fields['申请资源']=r.cpu+' CPU · '+r.memory_mb+' MB · 最长 '+duration(r.max_runtime_s)
  fields['Run ID']=retry.run_id
  for(const [label,h] of [['上一次任务',retry.previous],['后续任务',retry.superseded_by]]){
    if(h)fields[label]=button(h,()=>openTask(h),'handle')
  }
  content.append(section(title('调度结论'),facts(fields)))
  if(p.candidates?.length){
    const results={...states,accepted:'已接受',rejected:'已拒绝',queued_withdrawn:'排队后撤回'}
    const list=box('card list')
    for(const c of p.candidates){
      const unit=c.price_unit||p.price_unit
      const rate=unit?c.compute_per_min+' '+unit+'/min':'暂无报价'
      const result=c.excluded?'已排除 · '+c.excluded:results[c.tried]||c.tried||'未尝试'
      list.append(box('pad',box('line wrap',el('b','',c.server),badge(c.start_now?'可立即启动':'需排队'),hint(rate)),
        hint([result,c.detail].filter(Boolean).join(' · '))))
    }
    content.append(section(title('候选节点评估'),list))
  }
  content.append(el('details','',el('summary','','原始数据'),pretty({placement:p,retry})))
}
function openTask(h) {
  let tab='概览',follow=prefs.live
  go(async signal=>{
    const path=taskPath(h)
    const d=await shell.api(path,{signal})
    if(signal.aborted)return
    const t=d.task
    let running=active(t)
    const action=()=>running?'终止任务':'清理产物'
    const danger=button(action(),async()=>{
      const operation=running?'/cancel':'/cleanup'
      const msg=(running?'确认终止任务 ':'将永久删除远端任务目录及日志 ')+h+'？'
      if(!await (shell.confirm ? shell.confirm(msg) : window.confirm(msg)))return
      await shell.api(path+operation,{method:'POST'})
      notify('操作已完成');render()
    },'danger')
    const label=t=>states[t.state]+' · '+(t.result?.verdict||t.mode)
    const statusLine=title(label(t))
    root.replaceChildren(header(t.kind,danger),box('mono',h),statusLine,
      tabs(['概览','调度','日志','产物'],tab,v=>{tab=v;render()}))
    const content=section();root.append(content)
    if(tab==='概览'){
      const interval=Number(prefs.poll)
      if(running)statusLine.append(interval>0?hint('每 '+interval+'s 自动刷新'):button('刷新',refresh))
      function update(task){
        running=active(task)
        danger.textContent=action()
        statusLine.firstChild.textContent=label(task)
        if(!running)statusLine.replaceChildren(statusLine.firstChild)
        const u=task.usage
        content.replaceChildren(facts({'Campaign':campaign(task),'创建时间':new Date(task.created_at).toLocaleString(),
          '运行时间':u.run_s+' s','CPU':(u.cpu_s??'—')+' s','峰值内存':(u.peak_memory_mb??'—')+' MB',
          '申请资源':task.resources.cpu+' CPU · '+task.resources.memory_mb+' MB','上游依赖':task.after?.join(', ')||'—','消息':task.message||task.result?.error?.message}))
        if(task.result?.summary)content.append(pretty(task.result.summary))
      }
      function schedule(){
        if(running && interval>0 && !signal.aborted)timer=setTimeout(refresh,interval*1000)
      }
      async function refresh(){
        try {
          const next=await shell.api(path,{signal})
          if(!signal.aborted)update(next.task)
        } catch(e){report(e)}
        schedule()
      }
      update(t)
      schedule()
    }else if(tab==='调度'){
      placement(content,d)
    }else if(tab==='产物'){
      const outputs=Object.entries(t.result?.outputs||{})
      if(!outputs.length)content.append(empty('暂无产物'))
      for(const [k,p] of outputs)content.append(box('line card pad',box('grow',k,hint(p+' · '+bytes(d.outputs?.[k]?.size_bytes))),
        button('下载',()=>shell.download(path+'/outputs/'+enc(k),p.split('/').pop()))))
    }else{
      const log=el('pre','log')
      content.append(title('末尾 '+prefs.tail+' 行',button(follow?'停止跟随':'实时跟随',()=>{follow=!follow;render()})),log)
      await shell.stream(path+'/logs?tail='+prefs.tail+'&follow='+Number(follow),signal,row=>{
        if(row.done && running && !signal.aborted)render()
        if(row.done)return
        log.append(row.text??errors[row.error_code]??'日志不可用');log.scrollTop=log.scrollHeight
      })
    }
  })
}

function select(values,value,change) {
  const s=el('select','')
  for(const [v,label] of Object.entries(values))s.add(new Option(label,v))
  s.value=value
  s.onchange=()=>change(s.value)
  return s
}
function field(label,input) { return el('label','field',hint(label),input) }
function input(v='',placeholder='') {
  const i=el('input','')
  i.value=v;i.placeholder=placeholder;i.autocomplete='off'
  return i
}
async function settings(signal,add=false) {
  const path='config/servers'
  const data=await shell.api(path,{signal})
  if(signal.aborted)return
  const servers=data.servers
  const list=box('card list')
  const editor=box('')
  const change=async rows=>{
    await shell.api(path,{method:'PUT',body:{servers:rows}})
    events=[];stack[stack.length-1]=settings;render()
  }
  const rows=()=>servers.map(s=>({name:s.name,url:s.url,disabled:s.disabled,keep_secret:true}))
  function edit(index) {
    const s=servers[index]
    const name=input(s?.name || '','至少两个字符'),url=input(s?.url || '','https://…')
    const secret=input(),result=box('muted')
    const method=select({key_env:'环境变量',key_cmd:'命令',key:'密钥'},s&&s.auth_type!=='none'?s.auth_type:'key_env',reset)
    function reset(){
      const same=s?.auth_type===method.value
      secret.type=method.value==='key_env'?'text':'password'
      secret.value=same&&s.key_env||''
      secret.placeholder=same&&s.has_secret?'留空保留原凭证':method.value
      result.replaceChildren()
    }
    reset()
    function draft(){
      const row={name:name.value.trim(),url:url.value.trim(),disabled:s?.disabled||false,original:s?.name}
      if(secret.value)row[method.value]=secret.value
      else if(s?.auth_type===method.value&&s.has_secret)row.keep_secret=true
      else throw new Error('请填写凭证来源')
      return row
    }
    const test=button('测试连接与授权',async()=>{
      result.textContent='正在连接…'
      try{
        const row=draft()
        const res=await shell.api(path+'/test',{method:'POST',body:row,signal})
        result.textContent=res.ok?'已连接 · '+res.user+' · '+res.instance_id:res.error_message
        if(res.instance_changed){
          result.append(' · '+res.instance_id)
          if(s&&!s.disabled&&s.name===row.name&&s.url===row.url)result.append(accept(s.name))
          else result.append(' · 请先保存并启用节点，再核对指纹')
        }
      }catch(e){result.textContent=errors[e.message]||e.message}
    })
    editor.replaceChildren(box('card pad',title(s?'编辑服务器':'添加服务器',button('取消',()=>editor.replaceChildren())),
      field('别名',name),field('地址',url),field('授权方式',method),field('凭证',secret),result,
      box('line',test,button('保存',()=>{const next=rows();next[index]=draft();return change(next)},'primary'))))
    name.focus()
  }
  servers.forEach((s,i)=>{
    const ops=box('inline',button('编辑',()=>edit(i)),button(s.disabled?'启用':'停用',()=>{
      const next=rows();next[i].disabled=!s.disabled;return change(next)
    }),button('删除',async()=>{
      const msg='从本机移除 '+s.name+'？'
      if(await (shell.confirm ? shell.confirm(msg) : window.confirm(msg)))return change(rows().filter((_,j)=>i!==j))
    },'danger'))
    list.append(box('line wrap pad',box('grow',el('b','',s.name),hint(s.url+' · '+s.auth_type)),ops))
  })
  for(const [label,p] of [['用户配置',data.user_config_path],['项目配置',data.project_config_path]]){
    list.append(box('line pad',box('grow',label,hint(p||'未找到 .seancer.toml')),
      p?button('复制',async()=>{await (shell.copyText ? shell.copyText(p) : navigator.clipboard.writeText(p));notify('已复制')}):null,
      p&&shell.openConfig?button('打开',()=>shell.openConfig(p)):null))
  }
  const personal=box('card pad')
  for(const [key,label,values] of [
    ['live','实时流',{true:'开启',false:'关闭'}],['poll','回退轮询',{5:'5s',10:'10s',30:'30s',0:'手动'}],
    ['scope','默认任务范围',{'关注':'关注','全部':'全部'}],['tail','日志行数',{200:'200',500:'500'}],
    ['theme','主题',{'跟随系统':'跟随系统','浅色':'浅色','深色':'深色'}]]){
    personal.append(field(label,select(values,String(prefs[key]),v=>{
      prefs[key]=key==='live'?v==='true':v
      if(key==='scope')scope=v
      save()
    })))
  }
  root.replaceChildren(header('设置'),section(title('服务器与授权',button('添加服务器',()=>edit(servers.length),'primary')),editor,list),
    section(title('显示与刷新',hint('仅保存在本机')),personal))
  if(add)edit(servers.length)
}
Object.assign(prefs,await shell.api('preferences').catch(()=>({})))
scope=prefs.scope
document.documentElement.dataset.theme=prefs.theme
render()

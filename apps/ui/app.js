import shell from './shell.js'
import {active, taskView, changeFilter, taskOptions, taskPage, pageNumbers, shortCreated} from './tasks.js'
import {t as tr, setLang, currentLang, stored, errorText, clock, dateOnly, dateTime, relativeDate} from './i18n.js'
import {plainAnalogBadgeNodes} from './badges.js'

const root = document.querySelector('#app')
const prefs = {lang:'auto', live:true, poll:'10', scope:stored.all, tail:'200', theme:stored.auto}
const enc = encodeURIComponent
const stateLabel = state => tr(state || 'stateUpdate')
const authLabel = type => tr(({key_env:'environment',key_cmd:'command',key:'key',none:'noAuth'})[type] || 'noAuth')
const stack = [dashboard]
const nodeViews = new Map()
let home = 'dashboard', dashboardTasks, filter = 'all', controller, timer, noticeTimer, countdownTimer
let nodes = [], events = [], connected = false
let nextRefreshAt = 0, lastRefreshAt = '', refreshing = false, triggerRefresh = null
let updateInfo = null, updateDismissed = false, updateSlot = null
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
function drainBadge(n) {
  return n.info?.draining?el('small','badge draining',tr('draining')):null
}
function priceBadge(n) {
  const m=n.info?.price?.multiplier
  if(!(m>0))return null
  const b=el('small','badge multiplier',m+'×')
  b.title=tr('priceMultiplier')
  b.setAttribute('aria-label',b.title+' '+b.textContent)
  if(m>=1.5)b.classList.add(m>=3?'price-high':'price-elevated')
  return b
}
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
function credit(n) {
  if(n==null||Number.isNaN(n))return '—'
  const a=Math.abs(n)
  const d=a===0?0:a<1?4:a<100?2:1
  return Number(n.toFixed(d)).toString()
}
function capSummary(n) {
  const c=n.info?.capacity
  if(!c)return ''
  return tr('capacity',{free:c.free_cpu,total:c.total_cpu,memory:Math.round(c.free_memory_mb/1024)})
}
function sameWallet(a,b) {
  return Boolean(a&&b&&a.unit===b.unit&&a.cap===b.cap&&a.refill_period_s===b.refill_period_s&&a.next_refill_at===b.next_refill_at)
}
function groupNodes(list) {
  const byName=new Map(list.map(n=>[n.name,n]))
  const children=new Map()
  for(const n of list){
    if(n.relay_via&&byName.has(n.relay_via)){
      if(!children.has(n.relay_via))children.set(n.relay_via,[])
      children.get(n.relay_via).push(n)
    }
  }
  const clusters=[], standalone=[]
  for(const n of list){
    if(n.relay_via&&byName.has(n.relay_via))continue
    const kids=children.get(n.name)||[]
    if(kids.length||n.info?.relays?.length)clusters.push({entry:n,workers:kids})
    else standalone.push(n)
  }
  return {clusters,standalone}
}
function walletBar(b) {
  const pct=b.cap>0?Math.max(0,Math.min(100,(b.balance/b.cap)*100)):0
  const state=b.in_debt||!b.can_submit?'debt':pct<20?'low':''
  const fill=el('i','')
  fill.style.width=(b.balance<=0?100:pct)+'%'
  return el('span','wallet-bar '+state,fill)
}
function walletDetailLine(b) {
  const parts=[]
  if(b.running_cost>0)parts.push(tr('runningCost',{cost:credit(b.running_cost)}))
  const next=relativeDate(b.next_refill_at)
  if(next)parts.push(tr('nextCredit',{date:next,amount:credit(b.refill_amount)}))
  return parts.join(' · ')
}
function clusterCard({entry,workers}) {
  const all=[entry,...workers]
  const online=all.filter(n=>n.status==='online').length
  const b=entry.usage?.budget
  const shared=Boolean(b&&workers.some(w=>sameWallet(w.usage?.budget,b)))
  const user=entry.info?.user
  const left=box('cluster-title',
    dot(entry.status),
    el('b','',tr('cluster',{name:entry.name})),
    badge(tr('nodesOnline',{online,total:all.length})),
    user?badge('@'+user):null)
  const right=b?box('wallet-pill',
    box('wallet-val',
      b.in_debt||!b.can_submit?badge(tr('debt')):null,
      el('strong',b.in_debt||!b.can_submit?'danger':'',credit(b.balance)),
      hint('/ '+credit(b.cap)+' '+b.unit)),
    hint([shared?tr('shared'):tr('entryCredit'),walletDetailLine(b)].filter(Boolean).join(' · '))):null
  if(right&&b&&(b.in_debt||!b.can_submit))right.querySelector('.badge')?.classList.add('debt')
  const grid=box('cluster-grid',...all.map(n=>{
    const isEntry=n.name===entry.name
    const nb=n.usage?.budget
    const ownWallet=!isEntry&&nb&&!sameWallet(nb,b)
    const cap=capSummary(n)
    return button([
      box('inline',dot(n.status),el('b','',n.name),el('small',isEntry?'badge':'badge subtle',isEntry?tr('entry'):tr('relay')),priceBadge(n),drainBadge(n)),
      box('meta',hint(status(n,true)),cap?hint(cap):null),
      ownWallet?hint(tr('ownCredit')+' '+credit(nb.balance)+' '+nb.unit):null
    ],()=>go(signal=>node(signal,n.name)),'cluster-node')
  }))
  return box('card cluster',box('cluster-head',left,right),b?walletBar(b):null,grid)
}
function releaseLink(label, url, cls='') {
  if(!url)return null
  if(shell.openExternal)return button(label,()=>shell.openExternal(url),cls)
  const a=el('a','btn-link '+cls,label)
  a.href=url;a.target='_blank';a.rel='noopener noreferrer'
  return a
}
function aboutEcosystem() {
  const {url, label, nodes}=plainAnalogBadgeNodes(currentLang())
  const link=shell.openExternal
    ? button(nodes,()=>shell.openExternal(url),'pa-badge-link')
    : el('a','pa-badge-link',...nodes)
  if(!shell.openExternal){
    link.href=url;link.target='_blank';link.rel='noopener noreferrer'
  }
  link.setAttribute('aria-label',label)
  link.title=label
  return box('about-eco',hint(tr('ecosystem')),link)
}
function renderUpdateBanner() {
  if(!updateSlot)return
  updateSlot.replaceChildren()
  if(!updateInfo?.available||updateDismissed)return
  const url=updateInfo.release_url||updateInfo.releases_url
  updateSlot.append(box('card update-banner',
    box('inline',badge(tr('update')),el('b','',tr('newVersion',{version:updateInfo.latest_version})),hint(tr('current',{version:updateInfo.current_version}))),
    box('inline',releaseLink(tr('getUpdate'),url,'primary'),button(tr('dismiss'),()=>{updateDismissed=true;renderUpdateBanner()}))))
}
function updateStatusText(u) {
  if(!u)return tr('unchecked')
  if(u.error_code||u.error)return errorText(u.error_code||'update_failed',u.error_status)
  if(u.available)return tr('newVersion',{version:u.latest_version})
  if(u.current_version==='dev')return u.latest_version?tr('devLatest',{version:u.latest_version}):tr('dev')
  return u.latest_version?tr('latestVersion',{version:u.latest_version}):tr('latest')
}
async function checkUpdate(force=false) {
  try {
    const res=await shell.api(force?'update?force=1':'update')
    updateInfo=res
    if(force)updateDismissed=false
    renderUpdateBanner()
    return res
  } catch(e) {
    if(force)throw e
    return null
  }
}
const campaign = t=>t.labels?.campaign
const nodePath = name=>'servers/'+enc(name)
const taskPath = h=>'tasks/'+h.split('/').map(enc).join('/')
function notify(text) {
  const n = document.querySelector('#notice')
  n.textContent = text
  clearTimeout(noticeTimer)
  noticeTimer = setTimeout(()=>n.textContent='',4500)
}
function report(e) { if(e.name!=='AbortError') notify(errorText(e.message)) }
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
  return box('tabs',...items.map(v=>button(v==='x.*'?v:tr(v),()=>fn(v),v===selected?'selected':'')))
}
function go(page) { stack.push(page); window.scrollTo(0,0); render() }
function back() { stack.pop(); render() }
function header(label,...actions) {
  return el('header','',button(tr('back'),back),el('strong','grow',label),...actions)
}
async function render() {
  controller?.abort()
  if(typeof clearTimeout==='function')clearTimeout(timer)
  if(typeof clearInterval==='function')clearInterval(countdownTimer)
  countdownTimer = null
  controller = new AbortController()
  const {signal} = controller
  root.replaceChildren(empty(tr('loading')))
  try { await stack.at(-1)(signal) }
  catch(e) { if(!signal.aborted) root.replaceChildren(stack.length>1?header('Seancer'):el('h1','','Seancer'),
    empty(errorText(e.message)),button(tr('retry'),render)) }
}
function remember(list) {
  const map = new Map()
  for (const e of [...list,...events]) map.set(JSON.stringify([e.server,e.seq,!!e.gap]),e)
  events = [...map.values()].sort((a,b)=>(b.time||'').localeCompare(a.time||'')).slice(0,300)
}
function status(n,withBadge=false) {
  if(n.status!=='online') return stateLabel(n.status)
  const counts=[n.running && tr('runningCount',{n:n.running}),n.queued && tr('queuedCount',{n:n.queued})]
  if(n.info?.draining){
    const detail=[...counts,n.info.drain_reason].filter(Boolean)
    if(!withBadge || !detail.length)detail.unshift(tr('draining'))
    return detail.join(' · ')
  }
  return counts.filter(Boolean).join(' · ') || tr('online')
}
function taskRow(t) {
  const time=el('time','',shortCreated(t.created_at))
  time.dateTime=t.created_at
  time.title=dateTime(t.created_at)
  const name=box('inline',el('b','',t.kind),t.mode==='service'?badge('svc'):null,
    t.verdict==='fail'?el('small','badge verdict-fail',tr('fail')):null)
  const detail=el('span','muted',[t.handle.split('/')[0],campaign(t)].filter(Boolean).join(' · '),' · ',time)
  return button([dot(t.state),box('grow',name,detail),hint(stateLabel(t.state))],()=>openTask(t.handle),'row')
}

function pageButtons({page,pages},goTo) {
  const nav=el('nav','task-pages')
  nav.setAttribute('aria-label',tr('taskPages'))
  function link(label,n,text) {
    const b=button(label,()=>goTo(n))
    b.disabled=n<1||n>pages
    b.title=text
    b.setAttribute('aria-label',text)
    if(n===page)b.setAttribute('aria-current','page')
    return b
  }
  nav.append(link('‹',page-1,tr('prevPage')))
  for(const n of pageNumbers(page,pages))nav.append(n==='…'?hint(n):link(String(n),n,tr('pageNumber',{n})))
  nav.append(link('›',page+1,tr('nextPage')))
  return nav
}

// A native picker may be open. Apply only the latest set of choices on blur.
function updateChoices(control,label,values,selected) {
  if(document.activeElement===control){
    control.onblur=()=>{
      control.onblur=null
      // A choice made while open may have disappeared in the latest snapshot.
      if(control.value&&!values.includes(control.value))values.push(control.value)
      updateChoices(control,label,values,control.value)
    }
    return
  }
  const opts=control.options
  if(opts.length!==values.length+1||values.some((v,i)=>opts[i+1].value!==v)){
    control.replaceChildren(new Option(label,''),...values.map(v=>new Option(v,v)))
  }
  control.value=selected
}

function taskPanel(view,withServer=false) {
  let rows=[]
  const controls={}
  function change(key,value) {
    changeFilter(view,key,value)
    if(key==='range')dates.hidden=value!=='custom'
    draw()
  }
  function choice(key,label,options) {
    const control=select(options,view[key],v=>change(key,key==='size'?Number(v):v))
    control.setAttribute('aria-label',label)
    controls[key]=control
    return control
  }
  const search=controls.query=input(view.query,tr('taskSearch'))
  search.type='search'
  search.setAttribute('aria-label',search.placeholder)
  search.oninput=()=>change('query',search.value)
  const filters=box(withServer?'task-filters':'task-filters node-filters',search,
    choice('range',tr('timeRange'),{all:tr('allTime'),'1h':tr('lastHour'),'6h':tr('lastHours',{n:6}),
      '24h':tr('lastHours',{n:24}),'7d':tr('lastDays',{n:7}),'30d':tr('lastDays',{n:30}),custom:tr('customRange')}),
    withServer?choice('server',tr('taskServer'),{}):null,choice('kind',tr('taskKind'),{}),
    choice('state',tr('state'),{all:tr('allStates'),active:tr('activeTasks'),running:tr('running'),queued:tr('queued'),
      succeeded:tr('succeeded'),failed:tr('failed'),canceled:tr('canceled'),verdict_fail:tr('verdictFail')}))
  function bound(key,label) {
    const control=controls[key]=input(view[key])
    control.type='datetime-local'
    control.oninput=()=>change(key,control.value)
    return el('label','',hint(label),control)
  }
  const dates=box('task-dates',bound('from',tr('rangeFrom')),bound('to',tr('rangeTo')))
  dates.hidden=view.range!=='custom'
  const error=el('div','danger',tr('invalidRange'))
  error.setAttribute('role','alert')
  const count=hint('')
  count.setAttribute('aria-live','polite')
  const reset=button(tr('resetFilters'),()=>{
    Object.assign(view,taskView(view.size))
    for(const [key,control] of Object.entries(controls))control.value=view[key]
    dates.hidden=true
    draw()
  })
  const size=choice('size',tr('pageSize'),Object.fromEntries([20,50,100].map(n=>[n,tr('perPage',{n})])))
  const list=box('card list'), topPager=box('line task-pager task-pager-top'), pager=box('line task-pager')
  const element=el('section','task-panel',title(tr('tasks')),filters,dates,error,
    box('line task-count',box('inline',count,reset),size),topPager,list,pager)

  function draw() {
    const result=taskPage(rows,view)
    view.page=result.page
    error.hidden=!result.invalid
    reset.hidden=!result.filtered
    count.textContent=tr(result.filtered?'matchedTasks':'totalTasks',{count:result.count,total:rows.length})
    list.replaceChildren(...(result.count?result.items.map(taskRow):[empty(rows.length?tr('noMatchingTasks'):tr('noTasks'))]))
    const rangeText=result.first+'–'+result.last+' / '+result.count
    for(const [bar,scroll] of [[topPager,false],[pager,true]]){
      bar.hidden=!result.count
      bar.replaceChildren(hint(rangeText),pageButtons(result,n=>{
        view.page=n
        draw()
        if(scroll&&element.getBoundingClientRect().top<0)element.scrollIntoView({block:'start'})
      }))
    }
  }
  function update(servers) {
    rows=servers.flatMap(n=>n.tasks||[]).sort((a,b)=>Number(active(b))-Number(active(a))||b.created_at.localeCompare(a.created_at))
    const options=taskOptions(servers,rows,view)
    if(withServer)updateChoices(controls.server,tr('allServers'),options.servers,view.server)
    updateChoices(controls.kind,tr('allKinds'),options.kinds,view.kind)
    draw()
  }
  return {element,update}
}
function eventList(all=false) {
  const list = all?events.filter(e=>!e.gap && (filter==='all'||(filter==='state'?e.type==='task.state':e.type.startsWith('x.')))):
    events.filter(e=>!e.gap).slice(0,20)
  return box('list card',...list.map(e=>button([box('grow',el('b','',e.type==='task.state'?tr('stateEvent',{state:stateLabel(e.data?.to)}):e.type),
    hint(e.server)),hint(clock(e.time))],
    ()=>e.task?openTask(e.server+'/'+e.task):notify(JSON.stringify(e.data)),'row')),list.length?null:empty(tr('noEvents')))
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
    const unit=n.info.price.unit||tr('unpriced'), cost=n.usage.cost
    costs.set(unit,(costs.get(unit)||0)+cost.compute+cost.storage)
  }
  const metric=(label,value,note,...extra)=>box('card metric',hint(label),el('strong','',value),hint(note),...extra)
  const {clusters,standalone}=groupNodes(nodes)
  const wallets=[]
  for(const {entry,workers} of clusters){
    const b=entry.usage?.budget
    if(b)wallets.push({label:tr('cluster',{name:entry.name}),user:entry.info?.user,budget:b,shared:workers.some(w=>sameWallet(w.usage?.budget,b))})
    for(const w of workers){
      const wb=w.usage?.budget
      if(wb&&!sameWallet(wb,b))wallets.push({label:w.name,user:w.info?.user,budget:wb,shared:false})
    }
  }
  for(const n of standalone){
    if(n.usage?.budget)wallets.push({label:n.name,user:n.info?.user,budget:n.usage.budget,shared:false})
  }
  const grid=box('metrics',
    metric(tr('available'),online.length+' / '+nodes.length,tr('availability',{offline:nodes.length-online.length-pending,pending})),
    metric(tr('busy'),busy.length,tr('activity',{running,queued:busy.length-running,services:busy.filter(t=>t.mode==='service').length})),
    metric(tr('succeeded'),recent.filter(t=>t.state==='succeeded').length,tr('lastDay')),
    metric(tr('failed'),recent.filter(t=>t.state==='failed').length,tr('lastDay')),
    metric(tr('activeCPU'),tr('cores',{n:sum(busy,t=>t.resources.cpu)}),tr('cpuTime')+' '+duration(sum(rows,t=>t.usage.cpu_s))),
    metric(tr('activeRAM'),bytes(sum(busy,t=>t.resources.memory_mb)*1048576),tr('highestRAM')+' '+(peak?bytes(peak*1048576):'—')),
    metric(tr('machineTime'),duration(sum(rows,t=>t.usage.run_s)),tr('allOnline')),
    metric(tr('cost'),[...costs].map(([unit,n])=>credit(n)+' '+unit).join(' · ')||'—',tr('computeStorage')))
  for(const w of wallets){
    const b=w.budget
    const titleText=tr('wallet')+' · '+w.label+(w.user?' (@'+w.user+')':'')
    const val=credit(b.balance)+' / '+credit(b.cap)+' '+b.unit+(b.in_debt||!b.can_submit?' · '+tr('debt'):'')
    const note=[w.shared?tr('sharedAccount'):tr('nodeCredit'),walletDetailLine(b)].filter(Boolean).join(' · ')
    const card=metric(titleText,val,note,walletBar(b))
    card.classList.add('wide')
    if(b.in_debt||!b.can_submit)card.querySelector('strong')?.classList.add('danger')
    grid.append(card)
  }
  const disk=metric(tr('totalStorage'),measured.length?bytes(used)+' / '+bytes(quota):'—',
    measured.length?tr('data')+' '+bytes(storage('data_bytes'))+' · '+tr('tasks')+' '+bytes(storage('tasks_bytes')):tr('noUsage'),quota?bar:null)
  disk.classList.add('wide')
  grid.append(disk)
  root.append(section(grid))
  if(measured.length<online.length)root.append(hint(tr('partialUsage')))
  const dist=box('card list')
  const addNodeRow=(n,child=false)=>{
    const cap=capSummary(n)
    dist.append(button([
      dot(n.status),
      box('grow',box('inline',el('b','',n.name),child?badge(tr('relay')):n.info?.relays?.length?badge(tr('entry')):null),hint([status(n),cap].filter(Boolean).join(' · '))),
      hint(bytes(n.usage?.storage.used_bytes)),'›'
    ],()=>go(signal=>node(signal,n.name)),child?'row child-row':'row'))
  }
  for(const {entry,workers} of clusters){
    const b=entry.usage?.budget
    dist.append(box('group-sub',el('span','',tr('clusterSize',{name:entry.name,n:1+workers.length})),
      b?el('span','',tr('balance')+' '+credit(b.balance)+' / '+credit(b.cap)+' '+b.unit):null))
    addNodeRow(entry,false)
    for(const w of workers)addNodeRow(w,true)
  }
  for(const n of standalone)addNodeRow(n,false)
  root.append(section(title(tr('distribution')),dist))
}
function brandMark() {
  const ns='http://www.w3.org/2000/svg'
  const svg=document.createElementNS(ns,'svg')
  svg.setAttribute('class','mark')
  svg.setAttribute('viewBox','0 0 128 128')
  svg.setAttribute('aria-hidden','true')
  const add=(tag,attrs)=>{const n=document.createElementNS(ns,tag);for(const [k,v] of Object.entries(attrs))n.setAttribute(k,v);svg.append(n)}
  add('rect',{x:'1',y:'1',width:'126',height:'126',rx:'28',fill:'#0D1520',stroke:'#1F3044','stroke-width':'2'})
  for(const d of ['M64 13L71 20L64 27L57 20Z','M64 101L71 108L64 115L57 108Z','M20 57L27 64L20 71L13 64Z','M108 57L115 64L108 71L101 64Z'])add('path',{fill:'#2B95FF',d})
  for(const d of ['M42 32L52 42L42 52L32 42Z','M86 32L96 42L86 52L76 42Z','M42 76L52 86L42 96L32 86Z','M86 76L96 86L86 96L76 86Z'])add('path',{fill:'#00D4FF',d})
  add('path',{fill:'#FF9F1C',d:'M64 44L84 64L64 84L44 64Z'})
  return svg
}
function drawFleet(heading,fleet) {
  const {clusters,standalone}=groupNodes(nodes)
  heading.textContent=clusters.length&&!standalone.length?tr('clusters'):tr('nodes')
  fleet.replaceChildren(...clusters.map(clusterCard))
  if(standalone.length)fleet.append(box('nodes',...standalone.map(n=>{
    const b=n.usage?.budget, cap=capSummary(n)
    return button([
      box('inline',dot(n.status),el('b','',n.name),n.relay_via?badge(tr('via',{name:n.relay_via})):null,priceBadge(n),drainBadge(n)),
      hint([status(n,true),cap].filter(Boolean).join(' · ')),
      b?hint(tr('balance')+' '+credit(b.balance)+' / '+credit(b.cap)+' '+b.unit):null
    ],()=>go(signal=>node(signal,n.name)),'card node')
  })))
}
function dashboard(signal) {
  let refresh, syncCountdown = ()=>{}
  function draw() {
    if(refresh)return refresh()
    const indicator=dot('')
    const live=button([indicator,tr('liveToggle')],()=>{prefs.live=!prefs.live;save();render()},'inline')
    const refreshBtn=button('',()=>triggerRefresh?.(),'refresh-btn')
    syncCountdown=()=>{
      if(refreshing){
        refreshBtn.textContent=tr('refreshing')
      }else if(Number(prefs.poll)>0&&nextRefreshAt>0){
        const left=Math.max(0,Math.ceil((nextRefreshAt-Date.now())/1000))
        refreshBtn.textContent=tr('refreshIn',{n:left})
      }else{
        refreshBtn.textContent=tr('refreshManual')
      }
      refreshBtn.title=lastRefreshAt?tr('refreshUpdated',{time:clock(lastRefreshAt)}):tr('refreshHint')
    }
    function connection() {
      indicator.className='dot '+(prefs.live?(connected?'online':'queued'):'offline')
      live.title=prefs.live?(connected?tr('liveConnected'):tr('liveConnecting')):tr('liveOff')
      syncCountdown()
    }
    connection()
    root.replaceChildren(el('header','',el('h1','grow',brandMark(),'Seancer'),live,refreshBtn,button(tr('settings'),()=>go(settings))))
    updateSlot=box('')
    root.append(updateSlot)
    renderUpdateBanner()
    if(!nodes.length){
      root.append(box('welcome',el('h2','',tr('noNodes')),hint(tr('enableHint')),
        button(tr('addServer'),()=>go(signal=>settings(signal,true)),'primary')))
      return
    }
    root.append(tabs(['dashboard','summary'],home,v=>{home=v;refresh=null;draw()}))
    if(home==='summary')return summary()
    const heading=el('h2',''), fleet=box('clusters'), panel=taskPanel(dashboardTasks,true), recent=box('')
    root.append(section(box('line',heading),fleet),box('columns',panel.element,
      section(title(tr('keyEvents'),button(tr('viewAll'),()=>go(allEvents))),recent)))
    let shown
    refresh=()=>{
      connection()
      if(shown!==nodes){
        drawFleet(heading,fleet)
        panel.update(nodes)
        shown=nodes
      }
      recent.replaceChildren(eventList())
    }
    refresh()
  }
  return observe(signal,draw,()=>syncCountdown())
}
async function observe(signal,draw,onTick) {
  connected=false
  nextRefreshAt=0
  refreshing=false
  let pending=false
  const stopCountdown=()=>{
    if(typeof clearInterval==='function')clearInterval(countdownTimer)
    countdownTimer=null
  }
  stopCountdown()
  if(typeof setInterval==='function'&&onTick){
    countdownTimer=setInterval(()=>{if(!signal.aborted)onTick()},1000)
    signal.addEventListener('abort',stopCountdown,{once:true})
  }
  async function update() {
    if(pending||signal.aborted)return
    pending=true
    refreshing=true
    onTick?.()
    try {
      const data = await shell.api('overview',{signal})
      if(signal.aborted)return
      nodes=data.servers
      lastRefreshAt=new Date().toISOString()
      remember(nodes.flatMap(n=>n.events||[]))
      draw()
    } finally {
      refreshing=false
      pending=false
      onTick?.()
    }
  }
  await update()
  if(!nodes.length||signal.aborted){
    stopCountdown()
    return
  }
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
    if(signal.aborted||!Number(prefs.poll)){
      nextRefreshAt=0
      onTick?.()
      return
    }
    const ms=Number(prefs.poll)*1000
    nextRefreshAt=Date.now()+ms
    onTick?.()
    timer=setTimeout(async()=>{
      nextRefreshAt=0
      try { await update() } catch(e){report(e)}
      if(prefs.live&&!connected&&!signal.aborted)follow()
      poll()
    },ms)
  }
  triggerRefresh=async()=>{
    if(signal.aborted)return
    if(typeof clearTimeout==='function')clearTimeout(timer)
    nextRefreshAt=0
    try { await update() } catch(e){report(e)}
    if(prefs.live&&!connected&&!signal.aborted)follow()
    poll()
  }
  poll()
}
function allEvents(signal) {
  function draw() {
    root.replaceChildren(header(tr('allEvents')),title(tr('events'),tabs(['all','x.*','state'],filter,v=>{filter=v;draw()})))
    if(events.some(e=>e.gap))root.append(box('warning',tr('gap'),button(tr('resync'),()=>{events=[];render()})))
    root.append(eventList(true))
  }
  return observe(signal,draw)
}
function facts(fields) {
  return box('card facts',...Object.entries(fields).flatMap(([key,v])=>[hint(key),box('',v??'—')]))
}
function accept(name) {
  return button(tr('accept'),async()=>{
    const msg=tr('confirmInstance',{name})
    if(!await (shell.confirm ? shell.confirm(msg) : window.confirm(msg)))return
    await shell.api(nodePath(name)+'/accept',{method:'POST'})
    events=[];render()
  },'primary')
}
async function node(signal,name) {
  const n=await shell.api(nodePath(name),{signal})
  if(signal.aborted)return
  const cap=n.info?.capacity, load=n.info?.host_load
  const baseFields={[tr('address')]:n.url}
  if(n.info?.user)baseFields[tr('account')]=n.info.user
  if(n.relay_via)baseFields[tr('parentCluster')]=button(tr('gatewayName',{name:n.relay_via}),()=>go(s=>node(s,n.relay_via)),'handle')
  if(n.info?.relays?.length)baseFields[tr('workers')]=box('links',...n.info.relays.map(r=>button(r.name,()=>go(s=>node(s,r.name)),'badge')))
  baseFields[tr('fingerprint')]=n.info.instance_id||'—'
  baseFields[tr('state')]=n.error_code?errorText(n.error_code):status(n)
  const rate=priceBadge(n)
  if(rate)baseFields[tr('priceMultiplier')]=rate
  if(cap)baseFields[tr('schedCapacity')]=tr('freeCapacity',{cpu:cap.free_cpu,total:cap.total_cpu,mem:Math.round(cap.free_memory_mb/1024),ram:Math.round(cap.total_memory_mb/1024)})
  if(load)baseFields[tr('load')]=tr('loadValue',{one:load.load1.toFixed(2),five:load.load5.toFixed(2),n:load.cpu_count})
  root.replaceChildren(header(name),facts(baseFields))
  if(n.status==='instance_changed')root.append(box('warning',tr('verifyID'),accept(name)))
  const b=n.usage?.budget
  if(b){
    const entryNode=n.relay_via?nodes.find(x=>x.name===n.relay_via):null
    const childMatch=!n.relay_via&&nodes.some(x=>x.relay_via===n.name&&sameWallet(x.usage?.budget,b))
    const sharedLabel=entryNode&&sameWallet(entryNode.usage?.budget,b)?tr('sharedWith',{name:n.relay_via}):childMatch?tr('sharedAccount'):''
    const wcard=box('card',
      box('pad',
        box('line wrap',
          box('inline',el('b','',credit(b.balance)+' / '+credit(b.cap)+' '+b.unit),
            b.in_debt||!b.can_submit?el('small','badge debt',tr('debt')):null,
            sharedLabel?badge(sharedLabel):null),
          hint(tr('posted')+' '+credit(b.posted_balance)+(b.running_cost>0?' · '+tr('runningCost',{cost:credit(b.running_cost)}):''))),
        hint(tr('refill',{period:duration(b.refill_period_s),amount:credit(b.refill_amount),unit:b.unit,date:dateTime(b.next_refill_at)}))),
      walletBar(b))
    root.append(section(title(tr('wallet')),wcard))
  }
  const st=n.usage?.storage
  if(st) {
    const bars=box('card pad')
    for(const k of ['data','tasks']){
      const p=el('progress','');p.max=st.quota_bytes||1;p.value=st[k+'_bytes']
      bars.append(box('line',tr(k),hint(bytes(p.value)+' / '+bytes(st.quota_bytes))),p)
    }
    root.append(section(title(tr('storage')),bars))
  }
  if(n.status==='online'){
    if(!nodeViews.has(name))nodeViews.set(name,taskView())
    const panel=taskPanel(nodeViews.get(name))
    panel.update([n])
    root.append(section(title(tr('toolsKinds')),facts({[tr('tools')]:n.info.resources?.map(t=>t.name+' '+t.version).join(' · ')||'—',
      [tr('kinds')]:n.kinds?.map(t=>t.kind).join(' · ')||'—'})),panel.element)
  }
}
function placement(content,{explain:p,retry={}}) {
  content.append(hint(tr('routingHint')))
  if(!p)return content.append(empty(tr('noPlacement')))
  const strategy={cheapest_available:tr('cheapest'),priority:tr('priority')}[p.strategy]||p.strategy
  const r=p.resources
  const fields={[tr('target')]:p.server,[tr('strategy')]:strategy,[tr('reason')]:p.reason}
  if(p.pinned_by)fields[tr('pinned')]=p.pinned_by
  fields[tr('resources')]=r.cpu+' CPU · '+r.memory_mb+' MB · '+tr('maxTime',{time:duration(r.max_runtime_s)})
  fields[tr('buildID')]=retry.run_id
  for(const [label,h] of [[tr('prev'),retry.previous],[tr('next'),retry.superseded_by]]){
    if(h)fields[label]=button(h,()=>openTask(h),'handle')
  }
  content.append(section(title(tr('decision')),facts(fields)))
  if(p.candidates?.length){
    const results={accepted:tr('accepted'),rejected:tr('rejected'),queued_withdrawn:tr('withdrawn')}
    const list=box('card list')
    for(const c of p.candidates){
      const status=c.excluded==='draining'?el('small','badge draining',tr('draining')):c.excluded?el('small','badge subtle',tr('excluded')):badge(c.start_now?tr('startNow'):tr('queueRequired'))
      const rate=c.price_unit?c.compute_per_min+' '+c.price_unit+'/min':tr('noQuote')
      const result=c.excluded==='draining'?'':c.excluded||results[c.tried]||(c.tried?stateLabel(c.tried):tr('untried'))
      list.append(box('pad',box('line wrap',el('b','',c.server),status,hint(rate)),
        hint([result,c.detail].filter(Boolean).join(' · '))))
    }
    content.append(section(title(tr('candidates')),list))
  }
  content.append(el('details','',el('summary','',tr('raw')),pretty({placement:p,retry})))
}
function openTask(h) {
  let tab='overview',follow=prefs.live
  go(async signal=>{
    const path=taskPath(h)
    const d=await shell.api(path,{signal})
    if(signal.aborted)return
    const t=d.task
    let running=active(t)
    const action=()=>running?tr('cancelTask'):tr('cleanTask')
    const danger=button(action(),async()=>{
      const operation=running?'/cancel':'/cleanup'
      const msg=tr(running?'confirmCancel':'confirmClean',{handle:h})
      if(!await (shell.confirm ? shell.confirm(msg) : window.confirm(msg)))return
      await shell.api(path+operation,{method:'POST'})
      notify(tr('done'));render()
    },'danger')
    const label=t=>stateLabel(t.state)+' · '+tr(t.result?.verdict||t.mode)
    const statusLine=title(label(t))
    root.replaceChildren(header(t.kind,danger),box('mono',h),statusLine,
      tabs(['overview','placement','logs','outputs'],tab,v=>{tab=v;render()}))
    const content=section();root.append(content)
    if(tab==='overview'){
      const interval=Number(prefs.poll)
      if(running)statusLine.append(interval>0?hint(tr('refreshInterval',{seconds:interval})):button(tr('refresh'),refresh))
      function update(task){
        running=active(task)
        danger.textContent=action()
        statusLine.firstChild.textContent=label(task)
        if(!running)statusLine.replaceChildren(statusLine.firstChild)
        const u=task.usage
        content.replaceChildren(facts({[tr('campaign')]:campaign(task),[tr('created')]:dateTime(task.created_at),
          [tr('runtime')]:u.run_s+' s','CPU':(u.cpu_s??'—')+' s',[tr('peakRAM')]:(u.peak_memory_mb??'—')+' MB',
          [tr('resources')]:task.resources.cpu+' CPU · '+task.resources.memory_mb+' MB',[tr('after')]:task.after?.join(', ')||'—',[tr('message')]:task.message||task.result?.error?.message}))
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
    }else if(tab==='placement'){
      placement(content,d)
    }else if(tab==='outputs'){
      const outputs=Object.entries(t.result?.outputs||{})
      if(!outputs.length)content.append(empty(tr('noOutputs')))
      for(const [k,p] of outputs){
        const file=d.outputs?.[k], dir=file?.type==='dir'
        content.append(box('line card pad',box('grow',k,hint(p+' · '+(dir?tr('directory'):bytes(file?.size_bytes)))),
          dir?null:button(tr('download'),()=>shell.download(path+'/outputs/'+enc(k),p.split('/').pop()))))
      }
    }else{
      const log=el('pre','log')
      content.append(title(tr('tail',{n:prefs.tail}),button(follow?tr('stopFollow'):tr('follow'),()=>{follow=!follow;render()})),log)
      await shell.stream(path+'/logs?tail='+prefs.tail+'&follow='+Number(follow),signal,row=>{
        if(row.done && running && !signal.aborted)render()
        if(row.done)return
        log.append(row.text??errorText(row.error_code||'log_unavailable'));log.scrollTop=log.scrollHeight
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
    const name=input(s?.name || '',tr('aliasHint')),url=input(s?.url || '','https://…')
    const secret=input(),result=box('muted')
    const security=box('security')
    const sni=input(s?.server_name||'',tr('sniHint'))
    const proxy=select({'':tr('autoProxy'),direct:tr('direct'),env:tr('environment')},s?.proxy||'',()=>result.replaceChildren())
    const credentials=data.credentials||[]
    const modes={https:tr('plain'),ca:tr('privateCA'),mtls:tr('mtls')}
    if(s?.tls_custom_paths)modes.custom=tr('keepPaths')
    const initial=s?.tls_custom_paths?'custom':s?.tls_mode==='none'?'https':s?.tls_mode||'https'
    let tlsChanged=false, secretChanged=false
    const mode=select(modes,initial,()=>{tlsChanged=true;drawTLS()})
    const folder=el('select','')
    const details=box('muted')
    const selected=()=>credentials.find(v=>v.name===folder.value)
    function describe(){
      const v=selected()
      const expires=v?.not_after?' · '+tr('clientExpiry',{date:dateOnly(v.not_after)}):''
      const hasCA=!tlsChanged&&s?s.has_ca:v?.has_ca
      details.textContent=v?(hasCA?tr('privateCA'):tr('systemCA'))+(mode.value==='mtls'?expires:''):tr('folderHint')
      result.replaceChildren()
    }
    folder.onchange=()=>{tlsChanged=true;describe()}
    function drawTLS(){
      security.replaceChildren(field(tr('security'),mode))
      if(mode.value==='custom')security.append(hint(tr('customHint')))
      if(mode.value==='ca'||mode.value==='mtls'){
        folder.replaceChildren(new Option(tr('chooseFolder'),''))
        for(const v of credentials)if(mode.value==='ca'?v.has_ca:v.has_client_cert)folder.add(new Option(v.name,v.name))
        if(!tlsChanged&&s?.credential_dir){
          if(!Array.from(folder.options).some(o=>o.value===s.credential_dir))folder.add(new Option(s.credential_dir+' ('+tr('unavailable')+')',s.credential_dir))
          folder.value=s.credential_dir
        }
        security.append(field(tr('folder'),folder),details)
        describe()
      }
      security.append(field(tr('sni'),sni),field(tr('proxy'),proxy))
      result.replaceChildren()
    }
    drawTLS()
    secret.oninput=()=>{secretChanged=true}
    const methods={key_env:authLabel('key_env'),key_cmd:authLabel('key_cmd'),key:authLabel('key')}
    const method=select(methods,s&&s.auth_type!=='none'?s.auth_type:'key_env',reset)
    function reset(){
      const same=s?.auth_type===method.value
      secretChanged=false
      secret.type=method.value==='key_env'?'text':'password'
      secret.value=same&&s.key_env||''
      secret.placeholder=same&&s.has_secret?tr('keepSecret'):method.selectedOptions[0].text
      result.replaceChildren()
    }
    reset()
    function draft(){
      const row={name:name.value.trim(),url:url.value.trim(),disabled:s?.disabled||false,original:s?.name}
      if(s&&s.auth_type==='key_env'&&method.value==='key_env'&&!secretChanged)row.keep_secret=true
      else if(secret.value)row[method.value]=secret.value
      else if(s?.auth_type===method.value&&s.has_secret)row.keep_secret=true
      else throw new Error(tr('enterAuth'))
      row.server_name=sni.value.trim()
      row.set_server_name=true
      row.proxy=proxy.value
      row.reset_proxy=!proxy.value
      if(s&&(!tlsChanged||mode.value==='custom'))row.keep_tls=true
      else{
        row.tls_mode=mode.value
        if(mode.value==='ca'||mode.value==='mtls'){
          if(!selected())throw new Error(tr('chooseFolder'))
          row.credential_dir=folder.value
          row.system_ca=!selected().has_ca
        }
      }
      return row
    }
    const test=button(tr('test'),async()=>{
      result.textContent=tr('connecting')
      try{
        const row=draft()
        const res=await shell.api(path+'/test',{method:'POST',body:row,signal})
        result.textContent=res.ok?tr('connected')+' · '+res.user+' · '+res.instance_id:(errorText(res.error_code,res.error_status,res.error_message))
        if(res.tls_verified)result.append(' · '+tr('verified',{date:dateOnly(res.server_not_after)}))
        if(res.instance_changed){
          result.append(' · '+res.instance_id)
          if(s&&!s.disabled&&s.name===row.name&&s.url===row.url&&row.keep_secret&&row.keep_tls&&
             row.server_name===(s.server_name||'')&&row.proxy===(s.proxy||''))result.append(accept(s.name))
          else result.append(' · '+tr('saveBeforeCheck'))
        }
      }catch(e){result.textContent=errorText(e.message)}
    })
    editor.replaceChildren(box('card pad',title(s?tr('editServer'):tr('addServer'),button(tr('cancel'),()=>editor.replaceChildren())),
      field(tr('alias'),name),field(tr('address'),url),field(tr('auth'),method),field(tr('credential'),secret),security,result,
      box('line wrap',test,button(tr('save'),()=>{const next=rows();next[index]=draft();return change(next)},'primary'))))
    name.focus()
  }
  servers.forEach((s,i)=>{
    const ops=box('inline',button(tr('edit'),()=>edit(i)),button(s.disabled?tr('enable'):tr('disable'),()=>{
      const next=rows();next[i].disabled=!s.disabled;return change(next)
    }),button(tr('delete'),async()=>{
      const msg=tr('remove',{name:s.name})
      if(await (shell.confirm ? shell.confirm(msg) : window.confirm(msg)))return change(rows().filter((_,j)=>i!==j))
    },'danger'))
    list.append(box('line wrap pad',box('grow',el('b','',s.name),hint(s.url+' · '+authLabel(s.auth_type)+' · '+({none:'HTTP',https:'HTTPS',ca:tr('privateCA'),mtls:'mTLS'}[s.tls_mode]||'')+(s.tls_custom_paths?' · '+tr('custom'):''))),ops))
  })
  for(const [label,p] of [[tr('userConfig'),data.user_config_path],[tr('projectConfig'),data.project_config_path]]){
    list.append(box('line pad',box('grow',label,hint(p||tr('missingProject'))),
      p?button(tr('copy'),async()=>{await (shell.copyText ? shell.copyText(p) : navigator.clipboard.writeText(p));notify(tr('copied'))}):null,
      p&&shell.openConfig?button(tr('open'),()=>shell.openConfig(p)):null))
  }
  const personal=box('card pad')
  for(const [key,label,values] of [
    ['lang',tr('language'),{auto:tr('auto'),en:tr('english'),zh:tr('chinese')}],
    ['live',tr('live'),{true:tr('on'),false:tr('off')}],['poll',tr('poll'),{5:'5s',10:'10s',30:'30s',0:tr('manual')}],
    ['tail',tr('lines'),{200:'200',500:'500'}],
    ['theme',tr('theme'),{[stored.auto]:tr('auto'),[stored.light]:tr('light'),[stored.dark]:tr('dark')}]]){
    personal.append(field(label,select(values,String(prefs[key]),v=>{
      prefs[key]=key==='live'?v==='true':v
      save()
      if(key==='lang'){
        setLang(v)
        clearTimeout(noticeTimer)
        document.querySelector('#notice').textContent=''
        render()
      }
    })))
  }
  const about=box('card pad')
  const aboutBody=box('')
  function drawAbout() {
    const u=updateInfo
    const verText=u?(u.current_version==='dev'?'dev':'v'+u.current_version)+(u.commit&&u.commit!=='unknown'?' ('+u.commit+')':''):tr('reading')
    const url=u?.release_url||u?.releases_url||'https://github.com/many-question/seancer/releases'
    aboutBody.replaceChildren(
      box('line wrap',
        box('grow',el('b','',verText),hint(updateStatusText(u))),
        box('inline',
          button(tr('checkUpdates'),async()=>{
            const res=await checkUpdate(true)
            drawAbout()
            notify(updateStatusText(res))
          }),
          releaseLink(u?.available?tr('getUpdate'):tr('releases'),url,u?.available?'primary':''))),
      aboutEcosystem())
  }
  drawAbout()
  about.append(aboutBody)
  if(!updateInfo)checkUpdate(false).then(()=>{if(!signal.aborted)drawAbout()})
  root.replaceChildren(header(tr('settings')),section(title(tr('serversAuth'),button(tr('addServer'),()=>edit(servers.length),'primary')),editor,list),
    section(title(tr('display'),hint(tr('localOnly'))),personal),
    section(title(tr('about'),hint(tr('autoCheck'))),about))
  if(add)edit(servers.length)
}
Object.assign(prefs,await shell.api('preferences').catch(()=>({})))
setLang(prefs.lang)
dashboardTasks=taskView()
document.documentElement.dataset.theme=prefs.theme
render()
checkUpdate(false)

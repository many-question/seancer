const $ = selector => document.querySelector(selector)
const view = $('#view'), message = $('#message'), modal = $('dialog'), detail = $('#detail')
const hash = new URLSearchParams(location.hash.slice(1))
if (hash.has('key')) {
  sessionStorage.setItem('ops.key', hash.get('key'))
  history.replaceState(null, '', location.pathname + location.search)
}
const key = sessionStorage.getItem('ops.key')
$('#app').classList.toggle('panel', new URLSearchParams(location.search).get('shell') === 'panel')
const enc = encodeURIComponent
const pages = ['集群','用户与密钥','部署与 PDK']
let page = pages[0], fleet, node, busy = false

function el(tag, cls, ...parts) {
  const e = document.createElement(tag)
  e.className = cls
  e.append(...parts.filter(x=>x!=null))
  return e
}
const box = (cls,...parts)=>el('div',cls,...parts)
const line = (...parts)=>box('line',...parts)
const card = (...parts)=>box('card',...parts)
const hint = text=>el('small','',text)
const title = text=>el('h2','',text)
const badge = text=>el('span','badge',text)
const field = (text,input)=>el('label','field',hint(text),input)
function bytes(n) {
  if (n==null) return '—'
  const units=['B','KiB','MiB','GiB','TiB']
  let i=0
  while(n>=1024 && i<units.length-1){ n/=1024; i++ }
  return n.toFixed(i?1:0)+' '+units[i]
}
function button(text,fn,cls='') {
  const b=el('button',cls,text)
  b.type='button'
  b.onclick=()=>perform(fn)
  return b
}
function input(placeholder,value='') {
  const e=el('input','')
  e.placeholder=placeholder
  e.value=value
  return e
}
function select(items,value) {
  const e=el('select','')
  for (const [id,label] of items) e.add(new Option(label,id))
  e.value=value
  return e
}
function checkbox(label) {
  const c=input('')
  c.type='checkbox'
  return el('label','check',c,label)
}
async function request(path,body) {
  const r=await fetch('/api/'+path,{method:body?'POST':'GET',headers:{
    'X-Seancer-Key':key||'', 'Content-Type':'application/json'},body:JSON.stringify(body)})
  const data=await r.json()
  if(r.status===401) throw new Error('会话已失效，请打开 seancer-ops ui 输出的新地址')
  if(!r.ok) throw new Error(data.error||data.error_code)
  return data
}
async function single(path,body) {
  const row=(await request(path,body)).results[0]
  if(!row.ok) throw new Error(row.error)
  return row.data
}
async function perform(fn) {
  if(busy)return
  busy=true
  message.textContent='处理中…'
  $('#app').inert=true
  try {
    await fn()
    message.textContent=''
  } catch(e) {
    message.textContent=e.message
  } finally {
    busy=false
    $('#app').inert=false
  }
}
function show(...parts) {
  detail.replaceChildren(...parts)
  modal.showModal()
}
modal.onclose=()=>detail.replaceChildren()

function outcome(result) {
  const rows=result.results.map(r=>{
    const hashes=Object.entries(r.data?.sha256||{}).map(([file,hash])=>hint(file+' · '+hash))
    return card(line(el('b','',r.node),r.ok?'成功':'失败'),...hashes,
      r.error?box('error',r.error):null)
  })
  show(title(result.ok?'操作完成':'操作未全部完成'),...rows)
}
async function service(action,target,label) {
  const force=action!=='start' && target.force
  if(!confirm((force?'强制执行，可能中断运行中的任务。':'')+'确认'+label+'？'))return
  const result=await request('service/'+action,target)
  outcome(result)
  await refresh()
}
function cluster() {
  const rows=fleet.results
  const online=rows.filter(r=>r.data?.systemd?.active_state==='active' && r.data.admin)
  const metric=(label,value)=>box('metric',hint(label),el('strong','',value))
  const count=k=>rows.reduce((a,r)=>a+(r.data?.admin?.[k]||0),0)
  view.append(line(title(fleet.fleet),button('安全滚动重启',()=>service('restart',{all:true},'按清单顺序重启全部节点'))),
    box('metrics',metric('服务在线',online.length+' / '+rows.length),metric('运行中',count('running')),metric('排队中',count('queued'))))
  const grid=box('grid')
  for(const r of rows){
    const d=r.data||{}, a=d.admin, svc=d.systemd, disk=d.disk
    const state=svc?.active_state||(d.ssh?'未知':'无法连接')
    const logs=button('日志',async()=>show(title(r.node+' · 最近 100 行'),el('pre','',await single('logs/'+enc(r.node)))))
    const restart=button('安全重启',()=>service('restart',{node:r.node},'重启 '+r.node))
    const extra=el('details','',el('summary','','服务管理'))
    const force=checkbox('允许中断运行中的任务')
    extra.append(hint('实例 '+(a?.instance_id||'—')),hint('PID '+(svc?.main_pid??'—')+' · 重启 '+(svc?.n_restarts??'—')+' 次'),
      hint('Spectre '+(d.spectre_executable==null?'未配置':d.spectre_executable?'可执行':'不可执行')),
      force,line(...[['start','启动'],['stop','停止'],['restart','重启']].map(([op,text])=>button(text,
        ()=>service(op,{node:r.node,force:op!=='start'&&force.firstChild.checked},text+' '+r.node)))))
    grid.append(card(line(box('name',el('i',state==='active'?'on':''),el('b','',r.node),badge(r.role)),hint(state+' · '+r.elapsed_ms+' ms')),
      hint(d.version||'版本未知'),r.error?box('error',r.error):null,
      line('运行 '+(a?.running??'—')+' · 排队 '+(a?.queued??'—'),hint('磁盘可用 '+bytes(disk?.available_bytes))),
      box('tags',...(d.pdks||[]).map(p=>badge(p.name))),line(logs,restart),extra))
  }
  view.append(grid)
}

function tokenDialog(token) {
  const code=el('code','',token)
  const copy=el('button','','复制密钥')
  copy.type='button'
  copy.onclick=async()=>{
    try { await navigator.clipboard.writeText(code.textContent);copy.textContent='已复制' }
    catch { copy.textContent='请手动复制' }
  }
  show(title('请立即保存密钥'),hint('仅显示一次，关闭后无法再次查看。'),code,copy)
}
async function keys(user,container) {
  if(container.childElementCount){container.replaceChildren();return}
  const base='users/'+enc(user)+'/keys'
  const rows=await single(base+'?node='+enc(node))
  const desc=input('用途说明（可选）')
  container.append(line(desc,button('签发新密钥',async()=>{
    if(!confirm('为 '+node+' 上的 '+user+' 签发新密钥？'))return
    const {token}=await single(base,{node,desc:desc.value})
    tokenDialog(token)
    await users()
  },'primary')))
  for(const k of rows){
    container.append(box('item',line(el('b','',k.key_prefix+'…'),k.description,
      k.status==='active'?button('吊销',async()=>{
        if(!confirm('确认吊销 '+k.key_prefix+'…？'))return
        await single('keys/'+enc(k.key_id)+'/revoke',{node})
        await users()
      },'danger'):hint('已吊销')),hint(k.key_id+' · '+k.created_at)))
  }
}
const choices=()=>fleet.results.map(r=>[r.node,r.node])
async function wallet(base,list) {
  const {budget:b}=await single(base+'?node='+enc(node))
  if(!b){list.replaceChildren(hint('该节点未开启钱包'));return}
  const adjust=op=>async()=>{
    const amount=prompt('输入'+({add:'充值金额',sub:'扣减金额',set:'目标可用余额'})[op]+'（'+b.unit+'）')
    if(!amount?.trim())return
    await single(base+'/credit',{node,op,amount:amount.trim()})
    await wallet(base,list)
  }
  list.replaceChildren(
    line(el('b','',b.balance+' '+b.unit),hint('已入账 '+b.posted_balance+' · 运行中 '+b.running_cost)),
    hint('每 '+b.refill_period_s+' 秒补充 '+b.refill_amount+'，上限 '+b.cap+' · 下次 '+new Date(b.next_refill_at).toLocaleString()),
    line(button('充值',adjust('add')),button('扣减',adjust('sub')),button('设置余额',adjust('set')),button('补充策略',async()=>{
      const updates={node}
      for(const [key,label] of [['cap','上限'],['refill_amount','每次补充'],['period_s','周期秒数']]){
        const v=prompt(label+'（留空不改，default 恢复继承）')
        if(v===null)return
        if(v.trim())updates[key]=v.trim()
      }
      if(Object.keys(updates).length>1)await single(base+'/budget',updates)
      await wallet(base,list)
    })))
}
async function users() {
  const picker=select(choices(),node)
  picker.onchange=()=>perform(async()=>{node=picker.value;view.replaceChildren();await users()})
  view.replaceChildren(line(title('用户与密钥'),picker))
  const rows=await single('users?node='+enc(node))
  const name=input('用户名'),quota=input('配额，如 10GiB（可选）')
  view.append(card(line(name,quota,button('新建用户',async()=>{
    await single('users',{node,user:name.value.trim(),quota:quota.value.trim()})
    await users()
  },'primary'))))
  if(!rows.length)view.append(hint('暂无用户'))
  for(const u of rows){
    const base='users/'+enc(u.username),list=box('keys')
    view.append(card(line(el('b','',u.username),badge(u.disabled?'已停用':'启用中'),hint('配额 '+(u.quota_bytes==null?'默认':bytes(u.quota_bytes)))),
      line(hint('并发上限 · CPU '+(u.max_cpu??'默认')+' / 内存 MiB '+(u.max_memory_mb??'默认')),button('并发上限',async()=>{
        const fresh=await single(base+'?node='+enc(node)),curCPU=String(fresh.max_cpu??'default'),curMem=String(fresh.max_memory_mb??'default')
        const cpu=prompt('CPU 核数（当前 '+fresh.effective.max_cpu+'，0 不限，default 继承）',curCPU)
        if(cpu===null)return
        const memory=prompt('内存 MiB（当前 '+fresh.effective.max_memory_mb+'，0 不限，default 继承）',curMem)
        if(memory===null)return
        const body={node}
        if(cpu.trim()&&cpu.trim()!==curCPU)body.cpu=cpu.trim()
        if(memory.trim()&&memory.trim()!==curMem)body.memory_mb=memory.trim()
        if(Object.keys(body).length>1){await single(base+'/limits',body);await users()}
      })),
      line(button('钱包',()=>wallet(base,list)),button('密钥 · '+u.active_keys,()=>keys(u.username,list)),button('修改配额',async()=>{
        const size=prompt('输入容量（如 10GiB）或 default 恢复默认值',u.quota_bytes??'default')
        if(!size)return
        await single(base+'/quota',{node,quota:size.trim()})
        await users()
      }),button(u.disabled?'启用':'停用',async()=>{
        if(!confirm('确认'+(u.disabled?'启用':'停用')+' '+node+' 上的 '+u.username+'？'))return
        await single(base+'/state',{node,enabled:u.disabled})
        await users()
      },u.disabled?'':'danger')),list))
  }
}

async function deployment() {
  const target=select([...choices(),['','全部节点']],node)
  const kind=select([['bin','seancerd 二进制'],['adapter','适配器目录']],'bin')
  const file=input('运行 seancer-ops 的机器上的路径')
  const manifest=checkbox('同时覆盖 manifest.json'),restart=checkbox('发布后重启并验活'),force=checkbox('强制重启，允许中断任务')
  manifest.hidden=force.hidden=true
  kind.onchange=()=>manifest.hidden=kind.value!=='adapter'
  restart.firstChild.onchange=()=>force.hidden=!restart.firstChild.checked
  const deploy=button('验证并发布',async()=>{
    const body={path:file.value,restart:restart.firstChild.checked,
      with_manifest:!manifest.hidden&&manifest.firstChild.checked,force:!force.hidden&&force.firstChild.checked}
    if(!body.path)throw new Error('请填写本机路径')
    if(target.value)body.node=target.value
    else body.all=true
    if(!confirm('确认发布到 '+(target.value||'全部节点')+'？'+(body.with_manifest?' 将覆盖节点专有配置。':'')+
      (body.restart?(body.force?' 将强制重启。':' 将安全重启。'):'')))return
    const result=await request('deploy/'+kind.value,body)
    outcome(result)
    await refresh()
  },'primary')
  view.append(title('发布'),card(line(field('目标',target),field('内容',kind)),field('本机路径',file),
    manifest,restart,force,deploy),title('文件摘要 · SHA-256'))
  for(const r of fleet.results)view.append(card(el('b','',r.node),hint('seancerd · '+(r.data?.sha256||'—')),
    hint('run.py · '+(r.data?.adapter_sha256||'—'))))
  view.append(title('PDK 分布'))
  const models=await request('pdks')
  for(const r of models.results){
    const item=card(el('b','',r.node))
    if(!r.ok)item.append(box('error',r.error))
    else if(!r.data.length)item.append(hint('未配置'))
    else for(const p of r.data){
      item.append(line(badge(p.name),hint(p.exists?p.file_count+' 个文件 · '+(p.read_only?'只读':'可写'):'目录缺失')))
      for(const [variant,corners] of Object.entries(p.corners))item.append(hint((variant||'默认')+' · '+corners.join(' / ')))
    }
    view.append(item)
  }
}

async function render() {
  $('nav').replaceChildren(...pages.map(p=>button(p,async()=>{page=p;await render()},p===page?'selected':'')))
  view.replaceChildren()
  await [cluster,users,deployment][pages.indexOf(page)]()
}
async function refresh(){
  fleet=await request('fleet')
  node ||= fleet.entry
  await render()
}
$('#refresh').onclick=()=>perform(refresh)
perform(refresh)

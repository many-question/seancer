// Session-local list state.
export function taskView(size=20) {
  return {server:'',kind:'',state:'all',range:'all',from:'',to:'',query:'',size,page:1}
}

export function changeFilter(view,key,value) {
  view[key]=value
  view.page=1
}

export const active = task=>task.state==='running'||task.state==='queued'
const serverOf = task=>task.handle.split('/',1)[0]

export function taskOptions(nodes,rows,view) {
  const names=new Set([view.server]), kinds=new Set([view.kind]), cluster=new Map()
  for(const n of nodes){
    names.add(n.name)
    cluster.set(n.name,n.relay_via||n.name)
    for(const k of n.kinds||[])kinds.add(k.kind)
  }
  for(const row of rows){
    names.add(serverOf(row))
    kinds.add(row.kind)
  }
  const servers=[...names].filter(Boolean).sort((a,b)=>{
    const x=cluster.get(a)||a,y=cluster.get(b)||b
    return x.localeCompare(y)||Number(b===y)-Number(a===x)||a.localeCompare(b)
  })
  return {servers,kinds:[...kinds].filter(Boolean).sort()}
}

function matchesText(task,query) {
  const has=value=>value?.toLowerCase().includes(query)
  if(has(task.handle)||has(task.task_id)||has(task.kind)||has(task.campaign))return true
  return Object.entries(task.labels||{}).some(([key,value])=>has(key+':'+value)||has(key+'='+value))
}

const hours={'1h':1,'6h':6,'24h':24,'7d':168,'30d':720}

export function taskPage(rows,view,now=Date.now()) {
  const {server,kind,state,range,from,to,size}=view
  const query=view.query.trim().toLowerCase()
  const custom=range==='custom'
  const start=custom?(from?Date.parse(from):-Infinity):range==='all'?-Infinity:now-hours[range]*3600000
  const rawEnd=custom?(to?Date.parse(to):Infinity):Infinity
  const end=custom&&/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(to)?rawEnd+59999:rawEnd
  const invalid=!(start<=rawEnd)
  const filtered=!!server||!!kind||state!=='all'||range!=='all'||!!query
  const matches=invalid?[]:!filtered?rows:rows.filter(task=>{
    if(server&&serverOf(task)!==server || kind&&task.kind!==kind)return false
    if(state==='active'){
      if(!active(task))return false
    }else if(state==='verdict_fail'){
      if(task.verdict!=='fail')return false
    }else if(state!=='all'&&task.state!==state)return false
    if(range!=='all'){
      const date=Date.parse(task.created_at)
      if(!(date>=start&&date<=end))return false
    }
    return !query||matchesText(task,query)
  })
  const count=matches.length
  const pages=Math.max(1,Math.ceil(count/size))
  const page=Math.max(1,Math.min(pages,view.page))
  const offset=(page-1)*size
  return {filtered,invalid,count,pages,page,first:count?offset+1:0,last:Math.min(offset+size,count),items:matches.slice(offset,offset+size)}
}

export function pageNumbers(page,pages) {
  if(pages<=9)return Array.from({length:pages},(_,i)=>i+1)
  const result=[1]
  const start=Math.max(2,Math.min(page-2,pages-5))
  if(start>2)result.push('…')
  for(let i=start;i<start+5;i++)result.push(i)
  if(start+5<pages)result.push('…')
  result.push(pages)
  return result
}

export function shortCreated(value,now=new Date()) {
  const date=new Date(value)
  if(!Number.isFinite(date.getTime()))return ''
  const two=n=>String(n).padStart(2,'0')
  const hm=two(date.getHours())+':'+two(date.getMinutes())
  return date.toDateString()===now.toDateString()?hm+':'+two(date.getSeconds()):
    two(date.getMonth()+1)+'-'+two(date.getDate())+' '+hm
}

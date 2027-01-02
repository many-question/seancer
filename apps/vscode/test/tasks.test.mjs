import test from 'node:test'
import assert from 'node:assert/strict'
import {readFile} from 'node:fs/promises'
import {runInNewContext} from 'node:vm'
import * as tasks from '../../ui/tasks.js'
import {t, setLang, stored, dateTime, clock} from '../../ui/i18n.js'

const {taskView,changeFilter,taskPage,taskOptions,pageNumbers,shortCreated}=tasks
const now=new Date(2026,4,15,12).getTime()
const at=hours=>new Date(now-hours*3600000).toISOString()
const rows=[
  {handle:'entry/a1',state:'running',kind:'echo',labels:{campaign:'May',tag:'Blue'},created_at:at(1)},
  {handle:'worker/b2',state:'queued',kind:'sim.test',created_at:at(6)},
  {handle:'worker/b3',state:'succeeded',kind:'sim.test',verdict:'fail',created_at:at(24)},
  {handle:'entry/a4',state:'failed',kind:'echo',created_at:at(168)},
  {handle:'entry/a5',state:'canceled',kind:'sim.test',created_at:at(720)},
  {handle:'entry/a6',state:'succeeded',kind:'echo',task_id:'other-id',created_at:at(721)}
]
const page=filters=>taskPage(rows,{...taskView(),...filters},now)
const matches=filters=>page(filters).items.map(x=>x.handle.split('/')[1])

test('task state, verdict and combined filters',()=>{
  const states={running:['a1'],queued:['b2'],active:['a1','b2'],succeeded:['b3','a6'],
    failed:['a4'],canceled:['a5'],verdict_fail:['b3']}
  for(const [state,expected] of Object.entries(states)){
    const view=taskView()
    changeFilter(view,'state',state)
    assert.deepEqual(matches(view),expected)
  }
  assert.equal(page({}).filtered,false)
  assert.deepEqual(matches({server:'worker',kind:'sim.test',state:'active',range:'6h',query:'B2'}),['b2'])
  assert.deepEqual(matches({server:'worker',kind:'echo'}),[])
  for(const query of [' ENTRY/A1 ','May','TAG:blue','tag=BLUE','blu'])assert.deepEqual(matches({query}),['a1'])
  assert.deepEqual(matches({query:'WORKER'}),['b2','b3'])
  assert.deepEqual(matches({query:'Echo'}),['a1','a4','a6'])
  assert.deepEqual(matches({query:'OTHER-ID'}),['a6'])
})

test('choices include cluster members, task references, installed kinds and absent selections',()=>{
  const nodes=[{name:'zz',relay_via:'entry'},{name:'entry',kinds:[{kind:'echo'},{kind:'unused'}]},{name:'local'}]
  const options=taskOptions(nodes,rows,{server:'offline',kind:'missing'})
  assert.deepEqual(options.servers,['entry','zz','local','offline','worker'])
  assert.deepEqual(options.kinds,['echo','missing','sim.test','unused'])
})

test('rolling windows and local custom bounds are inclusive and reversible',()=>{
  for(const [range,count] of Object.entries({'1h':1,'6h':2,'24h':3,'7d':4,'30d':5,all:6}))
    assert.equal(page({range}).count,count,range)
  const range='custom',from='2026-05-14T12:00',to='2026-05-15T06:00'
  assert.deepEqual(matches({range,from,to}),['b2','b3'])
  assert.equal(page({range,from}).count,3)
  assert.equal(page({range,to}).count,5)
  assert.equal(page({range}).count,6)
  assert.equal(page({range,from:to,to:from}).invalid,true)
  assert.equal(page({range:'all',from:to,to:from}).invalid,false)
  const skewed=[{handle:'entry/f1',state:'running',kind:'echo',created_at:new Date(now+5000).toISOString()},
    {handle:'entry/m1',state:'succeeded',kind:'echo',created_at:new Date(Date.parse(to)+45000).toISOString()}]
  assert.equal(taskPage(skewed,{...taskView(),range:'1h'},now).count,1)
  assert.equal(taskPage(skewed,{...taskView(),range,from:to,to},now).count,1)
  assert.equal(shortCreated(at(1),new Date(now)),'11:00:00')
  assert.equal(shortCreated(at(24),new Date(now)),'05-14 12:00')
})

test('page ranges, ellipses, clamping and explicit filter changes',()=>{
  const view=taskView(),many=Array.from({length:391},(_,i)=>({...rows[0],task_id:String(i)}))
  assert.equal(view.size,20)
  assert.deepEqual(taskPage([],view),{invalid:false,filtered:false,count:0,pages:1,page:1,first:0,last:0,items:[]})
  assert.equal(taskPage(rows,view).pages,1)
  view.page=6
  const p=taskPage(many,view)
  assert.deepEqual([p.page,p.first,p.last,p.items[0].task_id],[6,101,120,'100'])
  assert.deepEqual(pageNumbers(p.page,p.pages),[1,'…',4,5,6,7,8,'…',20])
  assert.deepEqual(pageNumbers(1,4),[1,2,3,4])
  const reduced=taskPage(many.slice(0,41),view)
  assert.deepEqual([reduced.page,reduced.first,reduced.last],[3,41,41])
  for(const [key,value] of Object.entries(taskView(50))){
    if(key==='page')continue
    view.page=6
    changeFilter(view,key,value)
    assert.equal(view.page,1,key)
  }
  assert.equal(taskPage(many,view).items.length,50)
  changeFilter(view,'size',100)
  assert.equal(taskPage(many,view).items.length,100)
})

// Exercise the actual observe callbacks and shared renderer without a browser dependency.
async function mount() {
  class Element {
    constructor(tag){this.tag=tag}
    children=[]
    attributes={}
    classList={toggle(){},add(){}}
    setAttribute(key,v){this.attributes[key]=v}
    append(...items){this.children.push(...items)}
    replaceChildren(...items){this.children=items}
    add(opt){this.append(opt)}
    get options(){return this.children}
    getBoundingClientRect(){return {top:0}}
    tree(){return [this,...this.children.flatMap(c=>c instanceof Element?c.tree():[])]}
  }
  const root=new Element('main')
  const document={querySelector:()=>root,createElement:tag=>new Element(tag),createElementNS:(_,tag)=>new Element(tag)}
  const servers=['entry','worker'].map(name=>({name,status:'online',info:{},tasks:
    Array.from({length:45},(_,i)=>({...rows[0],handle:name+'/task'+i}))}))
  let poll,receive
  const shell={
    async api(path){return path==='overview'?{servers:[...servers]}:servers.find(n=>path==='servers/'+n.name)},
    stream(_,signal,onEvent,open){
      receive=onEvent
      open()
      return new Promise(resolve=>signal.addEventListener('abort',resolve))
    }
  }
  const src=await readFile(new URL('../../ui/app.js',import.meta.url),'utf8')
  const code=src.slice(src.indexOf('const root ='),src.indexOf('Object.assign(prefs,await'))
  setLang('en')
  const app=runInNewContext(code+'\ndashboardTasks=taskView();({dashboard,node})',{
    ...tasks,document,shell,stored,tr:t,clock,dateTime,setTimeout(fn){poll=fn},
    Option:class {constructor(text,value){this.text=text;this.value=value}}
  })
  const find=fn=>root.tree().find(fn)
  const byLabel=label=>find(e=>e.attributes['aria-label']===label)
  const state=()=>find(e=>e.attributes['aria-current']==='page')?.children[0]
  const feed=async seq=>{
    receive({server:'entry',type:'task.state',seq,data:{to:'running'},time:at(0)})
    await new Promise(resolve=>setImmediate(resolve))
  }
  return {app,servers,document,byLabel,find,state,feed,poll:()=>poll()}
}

test('poll and live state updates preserve the page, active field and open choices',async()=>{
  const {app,servers,document,byLabel,find,state,feed,poll}=await mount()
  const controller=new AbortController()
  await app.dashboard(controller.signal)
  const search=byLabel(t('taskSearch')),server=byLabel(t('taskServer')),range=byLabel(t('timeRange'))
  const size=byLabel(t('pageSize'))
  search.value='eChO'
  search.oninput()
  range.value='custom'
  range.onchange()
  const date=find(e=>e.type==='datetime-local')
  date.value='2026-01-01T00:00'
  date.oninput()
  await byLabel(t('nextPage')).onclick()
  document.activeElement=search
  await feed(1)
  assert.equal(state(),'2')
  assert.equal(byLabel(t('taskSearch')),document.activeElement)
  assert.equal(search.value,'eChO')
  assert.equal(find(e=>e.tag==='time').title,dateTime(at(1)))
  document.activeElement=server
  const old=server.options
  servers.push({name:'new',status:'online',tasks:[]})
  await poll()
  await feed(2)
  assert.equal(byLabel(t('taskServer')),server)
  assert.equal(server.options,old)
  assert.equal(document.activeElement,server)
  assert.equal(state(),'2')
  document.activeElement=date
  server.onblur()
  assert.ok(server.options.some(o=>o.value==='new'))
  await poll()
  assert.equal(find(e=>e.type==='datetime-local'),date)
  assert.equal(date.value,'2026-01-01T00:00')
  assert.equal(byLabel(t('timeRange')),range)
  assert.equal(byLabel(t('pageSize')),size)
  assert.equal(state(),'2')
  servers.splice(1)
  servers[0].tasks.length=10
  await feed(3)
  assert.equal(state(),'1')
  assert.equal(find(e=>e.type==='search'),search)
  await find(e=>e.children[0]===t('resetFilters')).onclick()
  assert.equal(search.value,'')
  assert.equal(range.value,'all')
  assert.equal(date.value,'')
  controller.abort()
})

test('node details omit the server picker and keep independent filters and pages',async()=>{
  const {app,byLabel,state}=await mount()
  const signal=new AbortController().signal
  await app.node(signal,'entry')
  assert.equal(byLabel(t('taskServer')),undefined)
  const search=byLabel(t('taskSearch'))
  search.value='tag:blue'
  search.oninput()
  await byLabel(t('nextPage')).onclick()
  assert.equal(state(),'2')
  await app.node(signal,'worker')
  assert.equal(byLabel(t('taskSearch')).value,'')
  assert.equal(state(),'1')
  await app.node(signal,'entry')
  assert.equal(byLabel(t('taskSearch')).value,'tag:blue')
  assert.equal(state(),'2')
})

test('state filter, custom bounds inline error, top/bottom pager sync, page size resets paging',async()=>{
  const {app,byLabel,find,state,servers}=await mount()
  servers[0].tasks.push(rows[2])
  const controller=new AbortController()
  await app.dashboard(controller.signal)
  assert.equal(find(e=>e.className==='task-panel').tree().find(e=>e.className==='tabs'),undefined)
  await byLabel(t('nextPage')).onclick()
  const size=byLabel(t('pageSize'))
  size.value='50'
  size.onchange()
  assert.equal(state(),'1')
  const status=byLabel(t('state'))
  status.value='succeeded'
  status.onchange()
  assert.ok(find(e=>e.children[0]===t('fail')))
  status.value='all'
  status.onchange()
  const range=byLabel(t('timeRange'))
  range.value='custom'
  range.onchange()
  const [from,to]=find(e=>e.className==='task-dates').children.map(label=>label.children[1])
  from.value='2026-05-15T10:00'
  from.oninput()
  to.value='2026-05-15T09:00'
  to.oninput()
  assert.equal(find(e=>e.attributes.role==='alert').hidden,false)
  assert.equal(find(e=>e.className==='line task-pager task-pager-top').hidden,true)
  assert.equal(find(e=>e.className==='line task-pager').hidden,true)
  to.value='2026-05-15T12:00'
  to.oninput()
  assert.equal(find(e=>e.attributes.role==='alert').hidden,true)
  assert.equal(find(e=>e.className==='line task-pager task-pager-top').hidden,false)
  assert.equal(find(e=>e.className==='line task-pager').hidden,false)
  assert.equal(state(),'1')
  const pagers=[find(e=>e.className==='line task-pager task-pager-top'),find(e=>e.className==='line task-pager')]
  assert.equal(pagers[0].children[0].children[0],pagers[1].children[0].children[0])
  const refreshBtn=find(e=>e.className==='refresh-btn')
  assert.ok(refreshBtn && /^↻ \d+s$/.test(refreshBtn.textContent))
  controller.abort()
})

test('dashboard recent events list shows up to 20 entries',async()=>{
  const {app,servers,find}=await mount()
  servers[0].events=Array.from({length:25},(_,i)=>({server:'entry',seq:i+1,type:'task.state',data:{to:'succeeded'},time:at(i*0.1)}))
  const controller=new AbortController()
  await app.dashboard(controller.signal)
  const columns=find(e=>e.className==='columns')
  const recentSection=columns.children[1]
  const eventRows=recentSection.tree().filter(e=>e.className==='row')
  assert.equal(eventRows.length,20)
  controller.abort()
})

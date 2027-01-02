import test from 'node:test'
import assert from 'node:assert/strict'
import {readFile} from 'node:fs/promises'
import {runInNewContext} from 'node:vm'
import {en,zh,t,resolveLang,setLang,currentLang,relativeDate,errorText,stored} from '../../ui/i18n.js'
import {PLAIN_ANALOG_BADGES,plainAnalogBadgeSpec} from '../../ui/badges.js'

test('shared UI dictionaries cover both languages with matching variables',async()=>{
  assert.deepEqual(Object.keys(en).sort(),Object.keys(zh).sort())
  const vars = s=>(s.match(/\{\w+\}/g)||[]).sort()
  for(const [key,text] of Object.entries(en)){
    assert.ok(text&&zh[key],key)
    assert.doesNotMatch(text,/\p{Script=Han}/u,key)
    assert.deepEqual(vars(text),vars(zh[key]),key)
  }
  for(const file of ['app.js','tasks.js','shells/http.js','shells/desktop.js','shells/vscode.js']){
    const src=await readFile(new URL('../../ui/'+file,import.meta.url),'utf8')
    assert.doesNotMatch(src,/\p{Script=Han}/u,file)
    for(const [,key] of src.matchAll(/\b(?:tr|t)\('([^']+)'/g))assert.ok(en[key],key)
  }
})

test('language resolution, local dates, error codes and interpolation',()=>{
  assert.equal(resolveLang('auto','zh-Hans'),'zh')
  assert.equal(resolveLang('auto','ZH-TW'),'zh')
  assert.equal(resolveLang('auto','es-ES'),'en')
  assert.equal(resolveLang('en','zh-CN'),'en')
  assert.equal(resolveLang('zh','en-US'),'zh')
  const now=new Date(2026,11,31,23,55), next=new Date(2027,0,1,0,10)
  for(const lang of ['zh','en']){
    setLang(lang)
    assert.equal(currentLang(),lang)
    assert.ok(relativeDate(next,now).startsWith(t('tomorrow')))
    assert.ok(relativeDate(now,now).startsWith(t('today')))
    assert.equal(relativeDate('invalid'),'')
    assert.equal(errorText('offline',503),t('error.server_http',{status:503}))
    assert.ok(errorText('update_http',404).includes('404'))
    assert.equal(errorText('tls_server_untrusted',0,'fallback'),t('error.tls_server_untrusted'))
    assert.ok(t('confirmInstance',{name:'$&{name}'}).includes('$&{name}'))
  }
})

test('placement distinguishes excluded nodes from queued and free quotes in both languages',async()=>{
  // Exercise the shared renderer without starting the shell or its refresh loop.
  const src=await readFile(new URL('../../ui/app.js',import.meta.url),'utf8')
  const element=()=>({children:[],append(...items){this.children.push(...items)}})
  const document={createElement:element,querySelector:()=>({classList:{toggle(){}}})}
  const code=src.slice(src.indexOf('const root ='),src.indexOf('Object.assign(prefs,await'))
  const {placement,status}=runInNewContext(code+'\n({placement,status})',{document,shell:{},stored,tr:t})
  const explain={server:'aa',price_unit:'cpu-min',resources:{cpu:1,memory_mb:128,max_runtime_s:60},candidates:[
    {server:'aa',start_now:true,price_unit:'cpu-min',compute_per_min:2,tried:'accepted'},
    {server:'bb',start_now:false,price_unit:'cpu-min',compute_per_min:0},
    {server:'cc',start_now:false,price_unit:'',compute_per_min:0,excluded:'policy',detail:'server restriction'},
    {server:'dd',excluded:'draining',detail:'upgrade'}
  ]}
  for(const lang of ['en','zh']){
    setLang(lang)
    const n={status:'online',info:{draining:true}}
    assert.equal(status(n,true),t('draining'))
    n.running=2
    n.queued=1
    n.info.drain_reason='upgrade'
    const detail=[t('runningCount',{n:2}),t('queuedCount',{n:1}),'upgrade'].join(' · ')
    assert.equal(status(n,true),detail)
    assert.equal(status(n),t('draining')+' · '+detail)
    const content=element()
    placement(content,{explain})
    const candidates=content.children.find(section=>section.children.at(-1)?.className==='card list')
    const rows=candidates.children.at(-1).children.map(row=>{
      const [line,detail]=row.children
      const [name,status,rate]=line.children
      return [name.children[0],status.className,status.children[0],rate.children[0],detail.children[0]]
    })
    assert.deepEqual(rows,[
      ['aa','badge',t('startNow'),'2 cpu-min/min',t('accepted')],
      ['bb','badge',t('queueRequired'),'0 cpu-min/min',t('untried')],
      ['cc','badge subtle',t('excluded'),t('noQuote'),'policy · server restriction'],
      ['dd','badge draining',t('draining'),t('noQuote'),'upgrade']
    ])
  }
})

test('offline PlainAnalog ecosystem badges are inline SVGs with no runtime fetches',()=>{
  for(const [lang,url] of [['en','https://plain-analog.github.io/'],['zh','https://plain-analog.github.io/zh/']]){
    const spec=plainAnalogBadgeSpec(lang)
    assert.equal(spec,PLAIN_ANALOG_BADGES[lang])
    assert.equal(spec.url,url)
    for(const variant of [spec.light,spec.dark]){
      assert.ok(variant.startsWith('<svg '))
      assert.ok(variant.endsWith('</svg>'))
      assert.doesNotMatch(variant,/https?:\/\/plain-analog\.github\.io/i)
    }
  }
})

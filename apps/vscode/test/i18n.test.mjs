import test from 'node:test'
import assert from 'node:assert/strict'
import {readFile} from 'node:fs/promises'
import {en,zh,t,resolveLang,setLang,relativeDate,errorText} from '../../ui/i18n.js'

test('shared UI dictionaries cover both languages with matching variables',async()=>{
  assert.deepEqual(Object.keys(en).sort(),Object.keys(zh).sort())
  const vars = s=>(s.match(/\{\w+\}/g)||[]).sort()
  for(const [key,text] of Object.entries(en)){
    assert.ok(text&&zh[key],key)
    assert.doesNotMatch(text,/\p{Script=Han}/u,key)
    assert.deepEqual(vars(text),vars(zh[key]),key)
  }
  for(const file of ['app.js','shells/http.js','shells/desktop.js','shells/vscode.js']){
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
    assert.ok(relativeDate(next,now).startsWith(t('tomorrow')))
    assert.ok(relativeDate(now,now).startsWith(t('today')))
    assert.equal(relativeDate('invalid'),'')
    assert.equal(errorText('offline',503),t('error.server_http',{status:503}))
    assert.ok(errorText('update_http',404).includes('404'))
    assert.equal(errorText('tls_server_untrusted',0,'fallback'),t('error.tls_server_untrusted'))
    assert.ok(t('confirmInstance',{name:'$&{name}'}).includes('$&{name}'))
  }
})

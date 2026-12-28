import {cp, rm} from 'node:fs/promises'

const source = new URL('../../ui/', import.meta.url)
const target = new URL('../media/ui/', import.meta.url)
await rm(target, {recursive:true, force:true})
for (const file of ['index.html','favicon.svg','app.js','i18n.js','app.css','shell.js','shells']) {
  await cp(new URL(file, source), new URL(file, target), {recursive:true})
}
await cp(new URL('../../../LICENSE', import.meta.url), new URL('../LICENSE', import.meta.url), {force:true})

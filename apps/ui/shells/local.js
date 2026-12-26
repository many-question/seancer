import {http} from './http.js'

const hash = new URLSearchParams(location.hash.slice(1))
const panel = new URLSearchParams(location.search).get('shell')==='panel'
if (hash.has('key')) {
  sessionStorage.setItem('seancer.key', hash.get('key'))
  sessionStorage.setItem('seancer.panel', String(panel || hash.get('shell') === 'panel'))
  history.replaceState(null, '', location.pathname + location.search)
}
const key = sessionStorage.getItem('seancer.key') || ''
export default {
  panel: panel || sessionStorage.getItem('seancer.panel')==='true',
  openConfig: null,
  ...http('', key)
}

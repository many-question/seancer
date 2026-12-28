import {t} from '../i18n.js'
import {http} from './http.js'

const {invoke} = window.__TAURI__.core
const {origin, key} = await invoke('backend_info').catch(error=>{
  document.querySelector('#app').textContent = t('error.desktop_start')
  throw error
})

export default {
  panel: false,
  ...http(origin, key),
  openConfig: path=>invoke('open_config', {path}).catch(()=>{throw new Error('desktop_config')}),
  openExternal: url=>invoke('open_url', {url}).catch(()=>{throw new Error('desktop_url')})
}

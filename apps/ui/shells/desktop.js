import {http} from './http.js'

const {invoke} = window.__TAURI__.core
const {origin, key} = await invoke('backend_info').catch(error=>{
  document.querySelector('#app').textContent = String(error)
  throw error
})

export default {
  panel: false,
  ...http(origin, key),
  openConfig: path=>invoke('open_config', {path}).catch(error=>{throw new Error(String(error))}),
  openExternal: url=>invoke('open_url', {url}).catch(error=>{throw new Error(String(error))})
}

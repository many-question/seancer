const vscode = require('vscode')
const fs = require('node:fs')
const os = require('node:os')
const path = require('node:path')
const {start, executable} = require('./backend')
const {createBridge} = require('./bridge')

let backend, current
function getBackend() {
  if (!backend) {
    const bin = executable(vscode.workspace.getConfiguration('seancer').get('binPath'), path.join(__dirname,'..'))
    const cwd = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath || os.homedir()
    backend = start(bin,{cwd}).catch(error=>{
      backend = undefined
      throw error
    })
  }
  return backend
}

async function shutdown() {
  const child = await backend?.catch(()=>null)
  backend = undefined
  await child?.shutdown()
}

const host = {
  async save(name, saveLabel) {
    const defaultUri = vscode.Uri.file(path.join(os.homedir(),name))
    const target = await vscode.window.showSaveDialog({defaultUri,saveLabel})
    if (target && target.scheme!=='file') throw new Error('host_path')
    return target?.fsPath
  },
  open: file=>vscode.window.showTextDocument(vscode.Uri.file(file)),
  confirm: async (message,label='Confirm')=>await vscode.window.showWarningMessage(message,{modal:true},label)===label,
  copy: text=>vscode.env.clipboard.writeText(text)
}

function activate(context) {
  const dev = path.resolve(context.extensionPath,'../ui')
  const packaged = path.join(context.extensionPath,'media/ui')
  const root = context.extensionMode===vscode.ExtensionMode.Development && fs.existsSync(dev) ? dev : packaged
  const ui = vscode.Uri.file(root)
  const template = fs.readFileSync(path.join(root,'index.html'),'utf8')

  function resolveWebviewView(view) {
    const web = view.webview
    web.options = {enableScripts:true, localResourceRoots:[ui]}
    const resource = name=>web.asWebviewUri(vscode.Uri.joinPath(ui,name)).toString()
    const csp = "default-src 'none'; style-src "+web.cspSource+"; script-src "+web.cspSource+";"
    const html = template.replace('<head>', '<head><meta http-equiv="Content-Security-Policy" content="'+csp+'">')
      .replace('./app.css',resource('app.css')).replace('./app.js',resource('app.js'))
    let bridge
    function reset() {
      bridge?.dispose()
      bridge = undefined
      web.html = ''
      if (view.visible) {
        bridge = createBridge(getBackend,host,msg=>web.postMessage(msg))
        web.html = html
      }
    }
    const messages = web.onDidReceiveMessage(msg=>bridge?.handle(msg))
    const visibility = view.onDidChangeVisibility(reset)
    current = {reset, stop:()=>bridge?.dispose()}
    view.onDidDispose(()=>{
      bridge?.dispose()
      visibility.dispose()
      messages.dispose()
      if (current?.reset===reset) current = undefined
    })
    reset()
  }

  context.subscriptions.push(
    vscode.window.registerWebviewViewProvider('seancer.sidebar',{resolveWebviewView},
      {webviewOptions:{retainContextWhenHidden:false}}),
    vscode.commands.registerCommand('seancer.focus',()=>vscode.commands.executeCommand('seancer.sidebar.focus')),
    vscode.commands.registerCommand('seancer.restart',async()=>{
      current?.stop()
      await shutdown()
      current?.reset()
      await getBackend()
    })
  )
}

async function deactivate() {
  current?.stop()
  await shutdown()
}

module.exports = {activate, deactivate}

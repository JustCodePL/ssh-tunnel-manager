import './app.css'
import '@xterm/xterm/css/xterm.css'
import App from './App.svelte'
import ToolApp from './ToolApp.svelte'
import ConsentApp from './ConsentApp.svelte'

const target = document.getElementById('app') as HTMLElement
const params = new URLSearchParams(location.search)
const windowName = params.get('window')
const consent = params.get('consent')

const app = consent
  ? new ConsentApp({ target, props: { requestId: consent } })
  : windowName
    ? new ToolApp({ target, props: { windowName } })
    : new App({ target })

export default app

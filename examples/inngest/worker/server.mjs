import { readFileSync } from 'node:fs'
import { createServer } from 'node:http'
import { Inngest } from 'inngest'
import { connect, ConnectionState } from 'inngest/connect'
import { eventName, openJobs, registerWorker, valid } from './jobs.mjs'

const page = readFileSync(new URL('./index.html', import.meta.url))
const jobs = openJobs('/data/jobs.sqlite')
function secret(name) {
  const key = readFileSync('/run/secrets/' + name, 'utf8').trim()
  if (!key) throw new Error('Empty ' + name)
  return key
}
const client = new Inngest({
  id: 'hive-example',
  baseUrl: new URL(process.env.INNGEST_BASE_URL).href,
  isDev: false,
  eventKey: secret('event-key'),
  signingKey: secret('signing-key'),
})
const worker = registerWorker(client, jobs)
const connection = await connect({
  apps: [{client, functions: [worker]}],
  handleShutdownSignals: [],
})

async function route(req, res) {
  function json(code, data) {
    res.writeHead(code, {'content-type': 'application/json', 'cache-control': 'no-store'})
    res.end(JSON.stringify(data))
  }
  if (req.method === 'GET') {
    if (req.url === '/') {
      res.writeHead(200, {'content-type': 'text/html; charset=utf-8'})
      return res.end(page)
    }
    if (req.url === '/internal/health') {
      return json(connection.state === ConnectionState.ACTIVE ? 200 : 503, {state: connection.state})
    }
    if (req.url === '/jobs') return json(200, jobs.list())
    const match = req.url.match(/^\/jobs\/([A-Za-z0-9_-]{1,64})$/)
    if (match) {
      const job = jobs.get(match[1])
      return job ? json(200, job) : json(404, {error: 'Job not found'})
    }
  }
  if (req.method !== 'POST' || req.url !== '/jobs') return json(404, {error:'Unknown route'})
  if (req.headers['content-type'] !== 'application/json') return json(415, {error:'Expected JSON'})
  let body = ''
  for await (const chunk of req) {
    body += chunk
    if (body.length > 1024) return json(413, {error: 'Request too large'})
  }
  let job
  try { job = JSON.parse(body) } catch {}
  if (!valid(job)) return json(400, {error:'Check ID, seconds and mode'})
  const {id, seconds, mode} = job
  const existing = jobs.get(id)
  if (existing && (existing.seconds !== seconds || existing.mode !== mode)) {
    return json(409, {error:'Job ID already in use'})
  }
  // An ambiguous send can be retried with the same event ID.
  if (!existing || existing.status === 'queued') {
    jobs.register({id, seconds, mode})
    try {
      await client.send({id, name: eventName, data: {id, seconds, mode}})
    } catch {
      return json(503, {error:'Delivery unconfirmed. Retry with the same ID.'})
    }
  }
  return json(202, jobs.get(id))
}

const server = createServer((req, res) => {
  route(req, res).catch(() => {
    if (!res.headersSent) res.writeHead(500)
    res.end('{"error":"Request failed"}')
  })
})
server.listen(3000, '0.0.0.0', () => console.log('Connected and listening on port 3000'))

function stop() {
  server.close()
  connection.close().catch(() => process.exit(1))
}
process.once('SIGTERM', stop)
process.once('SIGINT', stop)
await connection.closed
server.close(() => jobs.close())

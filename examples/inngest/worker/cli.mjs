const [action, id, duration, mode = 'normal'] = process.argv.slice(2)
let path, options
if (action === 'health') {
  path = '/internal/health'
} else if (action === 'status' && id) {
  path = '/jobs/' + encodeURIComponent(id)
} else if (action === 'submit' && id && duration) {
  path = '/jobs'
  options = {
    method: 'POST',
    headers: {'content-type':'application/json'},
    body: JSON.stringify({id, seconds:Number(duration), mode}),
  }
} else {
  console.error('Usage: node cli.mjs health | status ID | submit ID SECONDS [normal|interrupt]')
  process.exit(2)
}
try {
  const res = await fetch('http://127.0.0.1:3000' + path, {signal:AbortSignal.timeout(5000), ...options})
  console.log(await res.text())
  if (!res.ok) process.exitCode = 1
} catch {
  console.error('Worker not ready')
  process.exitCode = 1
}

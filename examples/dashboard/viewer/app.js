'use strict'

const offline = document.querySelector('#offline')
const sources = ['hive', 'host']
let snapshot, receivedAt, receivedTick

function cell(tag, text, className = '') {
  const element = document.createElement(tag)
  element.textContent = text ?? '—'
  element.className = className
  return element
}

function row(item, source) {
  const tr = document.createElement('tr')
  const name = cell('th', item.name)
  name.scope = 'row'
  const failed = item.state === 'failed' || item.health === 'unhealthy'
  const good = source === 'hive'
    ? item.state === 'running' && item.health === 'healthy'
    : item.state === 'active'
  const state = cell('td', item.state, failed ? 'bad' : good ? 'good' : '')
  tr.append(name, state)
  if (source === 'host') {
    tr.append(cell('td', item.substate))
  } else {
    name.append(cell('small', item.zone))
    if (item.health) state.append(cell('small', item.health, failed ? 'bad' : ''))
    const bytes = item.memoryBytes
    const memory = Number.isFinite(bytes) ? (bytes / 1048576).toFixed(1) + ' MiB' : null
    tr.append(cell('td', item.restarts), cell('td', memory))
  }
  return tr
}

function render(source, changed) {
  const section = document.getElementById(source)
  const data = snapshot?.sources[source]
  // Use the server clock for age. Keep it advancing through outages and device sleep.
  const elapsed = Math.max(Date.now() - receivedAt, performance.now() - receivedTick)
  const age = Number.isFinite(data?.observedAt)
    ? Math.max(0, Math.floor(snapshot.now - data.observedAt + elapsed / 1000)) : null
  let status = data?.status
  if (status === 'expired' || age >= 90) status = 'expired'
  else if (age === null || !['fresh', 'stale'].includes(status)) status = 'unavailable'
  else if (!offline.hidden || age >= 40) status = 'stale'

  const label = {fresh: 'Fresh', stale: 'Stale · last known', expired: 'Expired', unavailable: 'Unavailable'}
  section.querySelector('.age').textContent = label[status] + (age === null ? '' : ' · ' + age + 's ago')
  if (!changed && status === section.dataset.status) return
  section.dataset.status = status
  const rows = status === 'fresh' || status === 'stale' ? data.rows : []
  section.querySelector('tbody').replaceChildren(...rows.map(item => row(item, source)))
  section.querySelector('table').hidden = !rows.length
  const empty = section.querySelector('.empty')
  empty.hidden = rows.length > 0
  empty.textContent = status === 'expired' ? 'Waiting for a new observation.'
    : status === 'unavailable' ? 'No observation available.' : 'No entries reported.'
}

async function poll() {
  const start = performance.now()
  try {
    const response = await fetch('/api/snapshot', {cache: 'no-store', signal: AbortSignal.timeout(3500)})
    if (!response.ok) throw new Error('Snapshot unavailable')
    const next = await response.json()
    if (!Number.isFinite(next?.now) || !sources.every(key => {
      const rows = next.sources?.[key]?.rows
      return Array.isArray(rows) && rows.every(item => typeof item?.name === 'string')
    })) {
      throw new Error('Invalid snapshot')
    }
    snapshot = next
    receivedAt = Date.now()
    receivedTick = performance.now()
    offline.hidden = true
  } catch {
    offline.hidden = false
  }
  sources.forEach(source => render(source, true))
  setTimeout(poll, Math.max(0, 5000 - (performance.now() - start)))
}

poll()
setInterval(() => sources.forEach(source => render(source, false)), 1000)

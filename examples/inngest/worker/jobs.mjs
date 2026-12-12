import { DatabaseSync } from 'node:sqlite'
import { setTimeout as wait } from 'node:timers/promises'
import { NonRetriableError, RetryAfterError } from 'inngest'

export const eventName = 'hive/job.requested'

export function valid(job) {
  return typeof job?.id === 'string' && /^[a-zA-Z0-9_-]{1,64}$/.test(job.id)
    && Number.isInteger(job.seconds) && job.seconds >= 1 && job.seconds <= 86400
    && ['normal', 'interrupt'].includes(job.mode)
}

// SQLite stores the application's progress and receipts. Only Inngest knows
// when to wake the function and which steps it has already acknowledged.
export function openJobs(path) {
  const db = new DatabaseSync(path)
  db.exec(`
    CREATE TABLE IF NOT EXISTS jobs (
      id TEXT PRIMARY KEY, seconds INTEGER, mode TEXT,
      status TEXT DEFAULT 'queued', attempts INTEGER DEFAULT 0,
      applications INTEGER DEFAULT 0
    );
    CREATE TABLE IF NOT EXISTS receipts (
      id TEXT PRIMARY KEY, applied_at INTEGER DEFAULT (unixepoch())
    );
  `)
  const select = 'SELECT jobs.*, (SELECT count(*) FROM receipts WHERE id=jobs.id) AS effects FROM jobs'
  const get = id => db.prepare(select + ' WHERE jobs.id=?').get(id)
  function register({id, seconds, mode}) {
    db.prepare('INSERT OR IGNORE INTO jobs(id,seconds,mode) VALUES(?,?,?)').run(id, seconds, mode)
    const job = get(id)
    if (job.seconds !== seconds || job.mode !== mode) throw new NonRetriableError('Job ID already in use')
    return job
  }
  function prepare(data) {
    register(data)
    const attempt = db.prepare(`UPDATE jobs SET attempts=attempts+1,
      status=CASE WHEN attempts=0 THEN 'retrying' ELSE 'sleeping' END
      WHERE id=? AND status IN ('queued','retrying') RETURNING attempts`).get(data.id)
    if (attempt?.attempts === 1) throw new RetryAfterError('Demo retry', '2s')
  }
  function apply(id) {
    db.prepare(`UPDATE jobs SET applications=applications+1, status='applying'
      WHERE id=? AND status IN ('sleeping','applying')`).run(id)
    // The receipt is the side effect. A second delivery of the same step
    // sees the existing receipt even after an abrupt container replacement.
    return db.prepare('INSERT OR IGNORE INTO receipts(id) VALUES(?)').run(id).changes === 1
  }
  return {
    register, get, prepare, apply,
    list: () => db.prepare(select + ' ORDER BY jobs.rowid DESC LIMIT 25').all(),
    complete: id => db.prepare("UPDATE jobs SET status='completed' WHERE id=?").run(id),
    // A conflicting external event must not fail the original job.
    fail: ({id, seconds, mode}) => db.prepare(`UPDATE jobs SET status='failed'
      WHERE id=? AND seconds=? AND mode=? AND status!='completed'`).run(id, seconds, mode),
    close: () => db.close(),
  }
}

export function registerWorker(client, jobs) {
  return client.createFunction({
    id: 'demonstrate-replay',
    triggers: [{event: eventName}],
    retries: 4,
    onFailure: async ({event}) => {
      const job = event.data.event.data
      if (valid(job)) jobs.fail(job)
    },
  }, async ({event, step}) => {
    const data = event.data
    if (!valid(data)) throw new NonRetriableError('Invalid job')
    await step.run('prepare', () => jobs.prepare(data))
    await step.sleep('wait', data.seconds + 's')
    await step.run('write-receipt', async () => {
      const created = jobs.apply(data.id)
      if (created && data.mode === 'interrupt') await wait(30000)
    })
    return step.run('finish', () => {
      jobs.complete(data.id)
      return jobs.get(data.id)
    })
  })
}

import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mkdtempSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { Inngest, NonRetriableError, RetryAfterError } from 'inngest'
import { eventName, openJobs, registerWorker, valid } from './jobs.mjs'

const job = {id: 'job-3', seconds: 5, mode: 'normal'}

test('the installed SDK accepts the registration', () => {
  const client = new Inngest({id: 'example', isDev: false})
  const worker = registerWorker(client, {})
  assert.equal(worker.id(), 'demonstrate-replay')
})

test('the same job contract applies to submitted and external events', () => {
  assert.ok(valid(job))
  assert.ok(valid({...job, mode: 'interrupt'}))
  for (const invalid of [{id: ''}, {id: 'a/b'}, {id: 42}, {seconds: 1.5},
    {seconds: 0}, {seconds: 86401}, {mode: 'something-else'}]) {
    assert.equal(valid({...job, ...invalid}), false)
  }
  assert.equal(valid(null), false)
})

test('the first attempt asks Inngest for a retry, then sleeps and issues a receipt', async t => {
  const jobs = openJobs(':memory:')
  t.after(() => jobs.close())
  const handler = registerWorker({
    createFunction(opts, run) {
      assert.equal(opts.triggers[0].event, eventName)
      return run
    }
  }, jobs)
  let expected = 'sleeping'
  const step = {
    run: async (_id, fn) => fn(),
    sleep: async (_id, duration) => {
      assert.equal(duration, '5s')
      assert.equal(jobs.get(job.id).status, expected)
    },
  }
  const run = () => handler({event:{data:job}, step})
  await assert.rejects(run, RetryAfterError)
  assert.equal(jobs.get(job.id).status, 'retrying')
  assert.deepEqual({...await run()}, {
    ...job, status:'completed', attempts:2, applications:1, effects:1,
  })
  expected = 'completed'
  await run()
  assert.equal(jobs.list().length, 1)
  assert.equal(jobs.get(job.id).effects, 1)
})

test('interruption after commit allows replay without a duplicate receipt', t => {
  const folder = mkdtempSync(join(tmpdir(), 'hive-jobs-'))
  t.after(() => rmSync(folder, {recursive:true, force:true}))
  const filename = join(folder, 'jobs.sqlite')
  let jobs = openJobs(filename)
  assert.equal(jobs.register(job).status, 'queued')
  assert.throws(() => jobs.register({...job, seconds:25}), NonRetriableError)
  assert.throws(() => jobs.prepare(job), RetryAfterError)
  jobs.prepare(job)
  jobs.fail({...job, seconds:25})
  assert.equal(jobs.get(job.id).status, 'sleeping')
  assert.equal(jobs.apply(job.id), true)
  jobs.close()

  jobs = openJobs(filename)
  t.after(() => jobs.close())
  assert.equal(jobs.get(job.id).status, 'applying')
  assert.equal(jobs.apply(job.id), false)
  jobs.complete(job.id)
  assert.deepEqual({...jobs.get(job.id)}, {
    ...job, status:'completed', attempts:2, applications:2, effects:1,
  })
})

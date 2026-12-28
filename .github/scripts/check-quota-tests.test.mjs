import test from 'node:test'
import assert from 'node:assert/strict'
import {verify} from './check-quota-tests.mjs'

const events = (...pairs) => pairs.map(([Action, Test]) => JSON.stringify({Action, Test, Package: 'quota'}))
const valid = events(['start'], ['run','A'], ['pass','A'], ['pass'])
test('only aggregate a complete matching package', async () => {
  assert.deepEqual(await verify(valid, ['A']), {packages:1, tests:1, subtests:0})
  await assert.rejects(verify(valid, ['B']))
  await assert.rejects(verify(valid, ['other:A']))
  await assert.rejects(verify(valid, ['quota:A=3']))
  await assert.rejects(verify(valid, ['quota:A/pg']))
  const repeat = events(['start'], ['run','A'], ['pass','A'], ['run','A'], ['pass','A'], ['pass'])
  await verify(repeat, ['quota:A=2'])
  await verify(repeat, ['A=2'])
  for (const bad of ['quota','A=3','quota:A=1=2','A=01','A=']) await assert.rejects(verify(valid, [bad]))
  await verify(events(['start'], ['run','A'], ['run','A/pg'], ['pass','A/pg'], ['pass','A'], ['pass']), ['quota:A/pg'])
})
test('missing, malformed, skipped and incomplete suites fail closed', async () => {
  for (const input of [[], ['{}'], ['bad'], events(['start'],['pass']), valid.slice(0,-1),
    [...valid, ...valid], [...valid, ...events(['skip','A/sub'])],
    [...valid, ...events(['output'])], [...valid, ...events(['invalid'])],
    [...valid, ...events(['fail'])], events(['start'],['pass','A'],['pass'])]) {
    await assert.rejects(verify(input, []))
  }
})

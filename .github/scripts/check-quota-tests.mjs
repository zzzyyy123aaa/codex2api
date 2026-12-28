// Consume go test -json privately. Do not forward test output, fixture URLs or DSNs.
import {createInterface} from 'node:readline'
import {pathToFileURL} from 'node:url'
import {stdin, argv} from 'node:process'

export async function verify(lines, required) {
  const active = new Map(), completed = new Set(), passed = new Set(), counts = new Map()
  let tests = 0, subtests = 0
  for await (const line of lines) {
    const {Package: pkg, Test: name, Action: action} = JSON.parse(line)
    if (typeof pkg !== 'string' || !pkg || !['start','run','pass','output','pause','cont','bench'].includes(action) ||
        (name !== undefined && (typeof name !== 'string' || !name))) {
      throw new Error('failed, skipped or invalid event')
    }
    if (action === 'start') {
      if (name || active.has(pkg) || completed.has(pkg)) throw new Error('duplicate package')
      active.set(pkg, new Set())
    }
    if (!active.has(pkg)) throw new Error('package not active')
    if (action === 'run') {
      if (!name || active.get(pkg)?.has(name)) throw new Error('bad test start')
      active.get(pkg).add(name)
    }
    if (action !== 'pass') continue
    if (!name) {
      if (active.get(pkg)?.size !== 0 || !passed.has(pkg)) throw new Error('empty or incomplete package')
      active.delete(pkg)
      completed.add(pkg)
    } else {
      if (!active.get(pkg)?.delete(name)) throw new Error('unmatched test result')
      const key = pkg + ':' + name
      counts.set(key, (counts.get(key) ?? 0) + 1)
      if (name.includes('/')) subtests++
      else {
        tests++
        passed.add(pkg)
        counts.set(name, (counts.get(name) ?? 0) + 1)
      }
    }
  }
  if (!tests || active.size) throw new Error('incomplete coverage')
  for (const requirement of required) {
    const [key, times = '1', extra] = requirement.split('=')
    if (extra !== undefined || !/^[1-9][0-9]*$/.test(times) || counts.get(key) !== Number(times)) {
      throw new Error('incomplete coverage')
    }
  }
  return {packages: completed.size, tests, subtests}
}

if (argv[1] && import.meta.url === pathToFileURL(argv[1]).href) {
  try {
    console.log(JSON.stringify(await verify(createInterface({input: stdin}), argv.slice(2))))
  } catch {
    console.error('Incomplete quota acceptance. Inspect the isolated runner privately.')
    process.exitCode = 1
  }
}

import test from 'node:test'
import assert from 'node:assert/strict'
import http from 'node:http'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { internalFetch } from '../dist/index.js'

test('internalFetch routes over NEXTGIN_INTERNAL_SOCK when set', async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'nextgin-ifetch-'))
  const sock = path.join(dir, 'api.sock')
  const srv = http.createServer((req, res) => {
    const chunks = []
    req.on('data', (c) => chunks.push(c))
    req.on('end', () => {
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(JSON.stringify({ method: req.method, url: req.url, body: Buffer.concat(chunks).toString('utf8') }))
    })
  })
  await new Promise((resolve) => srv.listen(sock, resolve))

  const prev = process.env.NEXTGIN_INTERNAL_SOCK
  process.env.NEXTGIN_INTERNAL_SOCK = sock
  try {
    const res = await internalFetch('/api/echo', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ hello: 'uds' }),
    })
    assert.equal(res.status, 200)
    const data = await res.json()
    assert.deepEqual(data, { method: 'POST', url: '/api/echo', body: '{"hello":"uds"}' })
  } finally {
    if (prev === undefined) delete process.env.NEXTGIN_INTERNAL_SOCK
    else process.env.NEXTGIN_INTERNAL_SOCK = prev
    await new Promise((resolve) => srv.close(resolve))
    fs.rmSync(dir, { recursive: true, force: true })
  }
})

import http from 'node:http'

export interface InternalFetchInit {
  method?: string
  headers?: Record<string, string>
  body?: string | Uint8Array
}

/**
 * Fetches a Go API route from Next.js Server Components / Server Actions.
 *
 * On selfhost, uses `NEXTGIN_INTERNAL_SOCK` (0600 Unix domain socket) to bypass
 * TCP loopback overhead and TIME_WAIT port churn. Falls back to
 * `NEXTGIN_INTERNAL_URL` in dev or split targets.
 */
export async function internalFetch(path: string, init: InternalFetchInit = {}): Promise<Response> {
  const sock = process.env.NEXTGIN_INTERNAL_SOCK
  if (!sock) {
    const base = process.env.NEXTGIN_INTERNAL_URL ?? 'http://127.0.0.1:8080'
    return fetch(new URL(path, base).toString(), {
      method: init.method,
      headers: init.headers,
      body: init.body as BodyInit | undefined,
    })
  }

  const reqPath = path.startsWith('/') ? path : `/${path}`
  return new Promise<Response>((resolve, reject) => {
    const req = http.request(
      {
        socketPath: sock,
        path: reqPath,
        method: init.method ?? 'GET',
        headers: init.headers,
      },
      (res) => {
        const chunks: Buffer[] = []
        res.on('data', (c: Buffer) => chunks.push(c))
        res.on('end', () => {
          const outHeaders = new Headers()
          for (const [k, v] of Object.entries(res.headers)) {
            if (v === undefined) continue
            if (Array.isArray(v)) {
              for (const item of v) outHeaders.append(k, item)
            } else {
              outHeaders.set(k, v)
            }
          }
          const body = Buffer.concat(chunks)
          const status = res.statusCode ?? 500
          const noBody = status === 204 || status === 304 || (init.method ?? 'GET').toUpperCase() === 'HEAD'
          resolve(new Response(noBody ? null : body, { status, statusText: res.statusMessage, headers: outHeaders }))
        })
      },
    )
    req.on('error', reject)
    if (init.body !== undefined) {
      req.write(init.body)
    }
    req.end()
  })
}

export const SSR_CONTEXT_HEADER = 'x-nextgin-context'

export interface HeaderGetter {
  get(name: string): string | null
}

/**
 * Decodes Go-verified SSR context attached via `nextgin.WithSSRContext(r, data)`.
 * Returns `null` if the header is missing or malformed.
 */
export function readSSRContext<T = Record<string, unknown>>(headers: HeaderGetter): T | null {
  const raw = headers.get(SSR_CONTEXT_HEADER)
  if (!raw) return null
  try {
    const json = Buffer.from(raw, 'base64url').toString('utf8')
    return JSON.parse(json) as T
  } catch {
    return null
  }
}

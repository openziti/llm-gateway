// ApiError is a refusal or a failure in the shape every surface here shares,
// with the status it came with. status 0 is the client itself not answering.
export class ApiError extends Error {
  readonly status: number

  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

async function request(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<unknown> {
  let response: Response
  let text: string
  try {
    response = await fetch(path, {
      method,
      signal,
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
    text = await response.text()
  } catch {
    throw new ApiError(0, 'the client is not answering')
  }
  let parsed: unknown
  try {
    parsed = text === '' ? undefined : JSON.parse(text)
  } catch {
    throw new ApiError(response.status, `the answer (${response.status}) could not be read`)
  }
  if (!response.ok) {
    const envelope = parsed as { error?: { message?: string } } | undefined
    throw new ApiError(response.status, envelope?.error?.message ?? `the request was answered ${response.status}`)
  }
  return parsed
}

export const get = async <T>(path: string, signal?: AbortSignal) => (await request('GET', path, undefined, signal)) as T

export interface SetupRequest {
  zrok_share_token: string
  key: string
  zrok_account_token: string
  zrok_service: string
}

export const setUp = (setup: SetupRequest) => request('POST', '/api/setup', setup)

export const setDesktopSwitch = (setting: 'desktop_integrated' | 'start_at_login', enabled: boolean) =>
  request('POST', '/api/settings', { [setting]: enabled })

const hostPath = (host: string) => `/api/hub/hosts/${encodeURIComponent(host)}`

export const operateEngine = (host: string, engine: string, verb: 'start' | 'stop') =>
  request('POST', `${hostPath(host)}/engines/${encodeURIComponent(engine)}/${verb}`, {})

export const claimGpu = (host: string, gpu: number, note: string, grace: 'host' | 'none') =>
  request('POST', `${hostPath(host)}/gpus/${gpu}/claim`, { note, grace })

export const releaseGpu = (host: string, gpu: number) => request('POST', `${hostPath(host)}/gpus/${gpu}/release`)

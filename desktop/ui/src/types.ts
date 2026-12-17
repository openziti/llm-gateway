// what the client's own server says, from desktop/client/windowState.go.

export interface DoorRequest {
  at: string
  method: string
  path: string
  status: number
  ended: string
  duration_s: number
}

export interface ClientState {
  state: string
  detail: string
  hub_answer?: number
  name: string
  level: string
  models: string[]
  hub_version: string
  client_version: string
  zrok_enabled: boolean
  door: { url: string; requests: DoorRequest[] }
  settings: DesktopSettings
}

export interface DesktopSettings {
  configured: boolean
  desktop_supported: boolean
  desktop_integrated: boolean
  start_at_login: boolean
}

// what the hub says, relayed as it came, from the gateway's status package.
// only what the page draws is named here. a hub may be older or newer than
// this page, so a list can be missing and a state can be one not known here.

export interface Endpoint {
  name: string
  state: string
}

export interface Model {
  id: string
  pool?: string[]
  servable: boolean
}

export interface Gpu {
  index: number
  name: string
  memory_used_mib?: number
  memory_total_mib?: number
  other_mib?: number
  utilization_pct?: number
}

export interface Engine {
  name: string
  gpus?: number[]
  state: string
  since?: string
  endpoints?: string[]
  last_change?: { when: string; verb: string; by: string; why: string }
}

export interface Claim {
  gpu: number
  state: string
  since: string
  grace_until?: string
  by?: string
  note?: string
  stopped?: string[]
  conflicts?: string[]
}

export interface Host {
  name: string
  reachable: boolean
  polled_at?: string
  grace_s?: number
  gpus?: Gpu[]
  engines?: Engine[]
  claims?: Claim[]
}

export interface Snapshot {
  version: string
  started_at: string
  uptime_s: number
  in_flight: number
  endpoints?: Endpoint[]
  models?: Model[]
  hosts?: Host[]
}

export interface Bucket {
  requests: number
  errors: number
  duration_sum_s: number
  ttft_count: number
  ttft_sum_s: number
  tps_count: number
  tps_sum: number
  usage_count: number
  prompt_tokens: number
  completion_tokens: number
}

export interface Window {
  models?: { name: string; buckets?: Bucket[] }[]
}

export interface FeedRequest {
  seq: number
  at: string
  key: string
  provider: string
  endpoint: string
  model: string
  prompt_tokens?: number
  completion_tokens?: number
  duration_s: number
  ttft_s?: number
  tokens_per_s?: number
  error_type: string
}

export interface RequestPage {
  requests?: FeedRequest[]
  next: string
  gap: boolean
}

export interface Action {
  at: string
  by: string
  verb: string
  target: string
  why: string
  outcome: string
  error?: string
}

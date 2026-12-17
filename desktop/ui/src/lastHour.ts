import type { Bucket } from './types'

// LastHour is one model's hour. a mean over nothing measured is absent.
export interface LastHour {
  requests: number
  errors: number
  duration?: number
  firstToken?: number
  tokensPerSecond?: number
  tokens?: { prompt: number; completion: number }
}

export function lastHour(buckets: Bucket[]): LastHour {
  const sum = (pick: (bucket: Bucket) => number) => buckets.reduce((total, bucket) => total + pick(bucket), 0)
  const mean = (total: number, over: number) => (over > 0 ? total / over : undefined)
  const requests = sum((b) => b.requests)
  return {
    requests,
    errors: sum((b) => b.errors),
    duration: mean(sum((b) => b.duration_sum_s), requests),
    firstToken: mean(sum((b) => b.ttft_sum_s), sum((b) => b.ttft_count)),
    tokensPerSecond: mean(sum((b) => b.tps_sum), sum((b) => b.tps_count)),
    tokens: sum((b) => b.usage_count) > 0 ? { prompt: sum((b) => b.prompt_tokens), completion: sum((b) => b.completion_tokens) } : undefined,
  }
}

import type { ClientState } from './types'

export interface Words {
  title: string
  advice: string
  detail?: string // what was said, as it was said
}

export const changeLink = 'Change the share token or key'

// inWords says what state the client is in and what to do about it.
export function inWords(client: ClientState): Words {
  const detail = client.detail || undefined
  switch (client.state) {
    case 'not set up':
      return { title: 'Not set up', advice: 'Fill in what you were given, above.', detail }
    case 'no zrok environment':
      return { title: 'This machine is not enabled with zrok', advice: 'Give your zrok account’s token above, and the client enables it.' }
    case 'share not found':
      return { title: 'Share not found', advice: 'zrok does not know the share token. Check it with the hub’s owner, and correct it with “Change the share token or key”.' }
    case 'not granted':
      return { title: 'Not granted', advice: 'The share exists, and your zrok account may not use it yet. Ask the hub’s owner to grant your account. The client connects by itself once they have.' }
    case 'connecting':
      return { title: 'Connecting', advice: 'Reaching the hub. If this lasts, check this machine’s network.', detail }
    case 'hub unreachable':
      return { title: 'Hub unreachable', advice: 'Nothing is answering behind the share or address. The client keeps trying, and comes back by itself when the hub does.', detail }
    case 'key refused':
      if (client.hub_answer === 401) {
        return { title: 'Key refused', advice: 'The hub does not accept this client’s key. Check your key with the hub’s owner, and correct it with “Change the share token or key”. Assistants with keys of their own are still served.' }
      }
      return { title: 'The hub did not say who you are', advice: 'It can be reached, and it answered something other than an identity. Assistants are still served. What it said:', detail }
    case 'connected':
      return { title: 'Connected', advice: 'The lab’s models are on this machine.' }
    default:
      return { title: client.state, advice: '', detail }
  }
}

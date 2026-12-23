import { describe, expect, it } from 'vitest'
import { reloadOnMissingScript } from '../../src/lib/reload-once'

function page(storage?: Pick<Storage, 'getItem' | 'setItem'>) {
  const target = new EventTarget(), items = new Map<string, string>()
  const state = { reloads: 0, time: 1_000_000 }
  reloadOnMissingScript(target, storage ?? { getItem: key => items.get(key) ?? null, setItem: (key, value) => { items.set(key, value) } },
    () => { state.reloads++ }, () => state.time)
  const fail = () => {
    const event = new Event('vite:preloadError', { cancelable: true })
    target.dispatchEvent(event)
    return event.defaultPrevented
  }
  return { state, fail }
}

describe('a script of an older version that is gone', () => {
  it('reloads the page once, and again only a minute later', () => {
    const { state, fail } = page()
    expect(fail()).toBe(true)
    expect(state.reloads).toBe(1)
    state.time += 59_999
    expect(fail()).toBe(false) // the error shows, as without this
    expect(state.reloads).toBe(1)
    state.time += 1
    expect(fail()).toBe(true)
    expect(state.reloads).toBe(2)
  })
  it('does not reload when it cannot remember that it did', () => {
    const { state, fail } = page({ getItem() { throw new Error('denied') }, setItem() { throw new Error('denied') } })
    expect(fail()).toBe(false)
    expect(state.reloads).toBe(0)
  })
})

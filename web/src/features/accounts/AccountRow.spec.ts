import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'

import type { Account } from '@/api/types'
import { useAccountsStore } from '@/stores/accounts'
import { setupApp } from '@/test/app'
import { makeAccount } from '@/test/fixtures'

import AccountRow from './AccountRow.vue'

async function render(account: Account, opts: { open?: boolean; narrow?: boolean } = {}) {
  const { plugins } = await setupApp()
  useAccountsStore().replaceAll([account])
  return mount(AccountRow, {
    props: { account, now: Date.now(), open: opts.open ?? false, narrow: opts.narrow ?? false },
    global: { plugins },
  })
}

describe('AccountRow', () => {
  it('shows the signed-in email on the second line and the kind label with the full email in details', async () => {
    const account = makeAccount({
      kind: 'isolated',
      email: 'alice@example.com',
      busy: 1,
      maxConcurrent: 2,
      quota: { source: 'active', plan: 'Pro', groups: [] },
    })
    const wrapper = await render(account, { open: true })
    const line = wrapper.get('.row__kind')
    expect(line.text()).toContain('alice@example.com')
    expect(line.text()).not.toContain('Subscription')
    expect(line.attributes('title')).toBe('Subscription · Own sign-in · alice@example.com')
    expect(line.find('.row__slots-inline').text()).toContain('1/2')

    const meta = wrapper.get('.row__details .row__meta')
    expect(meta.text()).toContain('Subscription · Own sign-in')
    expect(meta.text()).toContain('Pro')
    expect(meta.text()).toContain('alice@example.com')
  })

  it('shows the kind label on the second line when there is no email', async () => {
    const wrapper = await render(makeAccount({ kind: 'system' }), { open: true })
    const line = wrapper.get('.row__kind')
    expect(line.text()).toContain('Subscription · This computer')
    expect(line.attributes('title')).toBeUndefined()
    expect(wrapper.find('.row__details .row__meta').exists()).toBe(false)
  })

  it('shows API key · provider for an API-key account as before', async () => {
    const wrapper = await render(
      makeAccount({
        kind: 'api-key',
        backend: 'claude',
        provider: 'deepseek',
        keyHint: '…abcd',
      }),
      { open: true },
    )
    const line = wrapper.get('.row__kind')
    expect(line.text()).toContain('API key · deepseek')
    expect(line.attributes('title')).toBeUndefined()
    expect(wrapper.get('.row__details .row__meta').text()).toContain('key …abcd')
  })
})

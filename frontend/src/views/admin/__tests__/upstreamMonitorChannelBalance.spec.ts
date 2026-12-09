import { describe, expect, it } from 'vitest'
import { resolveChannelBalance } from '../upstreamMonitorChannelBalance'

describe('resolveChannelBalance', () => {
  it('优先使用 Key 自身余额', () => {
    expect(resolveChannelBalance({ balance: 3.21, wallet_balance: 9.9, unlimited: true })).toEqual({
      source: 'key',
      amount: 3.21,
      unlimitedNote: true,
    })
  })

  it('Key 余额读不到时回退到账户余额（远桥云无限额度渠道）', () => {
    expect(resolveChannelBalance({ balance: null, wallet_balance: 11.045114, unlimited: true })).toEqual({
      source: 'account_wallet',
      amount: 11.045114,
      unlimitedNote: true,
    })
  })

  it('0 余额也要算有效金额，不能当成读不到', () => {
    expect(resolveChannelBalance({ balance: 0, wallet_balance: 5, unlimited: false })).toEqual({
      source: 'key',
      amount: 0,
      unlimitedNote: false,
    })
    expect(resolveChannelBalance({ balance: null, wallet_balance: 0, unlimited: true })).toEqual({
      source: 'account_wallet',
      amount: 0,
      unlimitedNote: true,
    })
  })

  it('两边都读不到且是无限额度才显示无限额度，且不再重复提示 Key 不限额', () => {
    expect(resolveChannelBalance({ balance: null, wallet_balance: null, unlimited: true })).toEqual({
      source: 'unlimited',
      amount: null,
      unlimitedNote: false,
    })
  })

  it('有限额度的渠道不显示 Key 不限额副行', () => {
    expect(resolveChannelBalance({ balance: 7.95, wallet_balance: null, unlimited: false })).toEqual({
      source: 'key',
      amount: 7.95,
      unlimitedNote: false,
    })
  })

  it('两边都读不到且非无限额度时留空（不猜金额）', () => {
    expect(resolveChannelBalance({ balance: undefined, wallet_balance: undefined, unlimited: false })).toEqual({
      source: 'none',
      amount: null,
      unlimitedNote: false,
    })
  })
})

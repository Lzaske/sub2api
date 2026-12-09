/**
 * 合并行里「逐渠道余额」的取值口径。
 *
 * 背景：站点级合并后，同一站点的多个渠道共用一份账户余额（wallet_balance），
 * 但每个渠道自己的 Key 余额（balance）可能读不到——典型是无限额度套餐，账单
 * 端点只回哨兵值，真实余额只在账户管理接口里。站点行（代表渠道）早就会回退到
 * wallet_balance，渠道行原来只认 balance，于是同一站点下「代表渠道有金额、其它
 * 渠道显示无限额度」。
 *
 * 这里把取值顺序统一成与站点行一致：Key 余额 → 账户余额 → 无限额度 → 空；
 * 并且当金额来自账户余额但 Key 本身不限额时，额外返回 unlimitedNote 供页面加
 * 「Key 不限额」副行，避免把「钱包还有钱」误读成「Key 有额度」。
 */

import type { UpstreamMonitorChannel } from '../../api/admin/upstreamMonitor'

export type ChannelBalanceSource = 'key' | 'account_wallet' | 'unlimited' | 'none'

export interface ChannelBalanceView {
  source: ChannelBalanceSource
  amount: number | null
  // 金额已显示，但 Key 本身是不限额的：副行提示「Key 不限额」。
  unlimitedNote: boolean
}

type ChannelBalanceInput = Pick<UpstreamMonitorChannel, 'balance' | 'wallet_balance' | 'unlimited'>

export function resolveChannelBalance(channel: ChannelBalanceInput): ChannelBalanceView {
  const keyBalance = channel.balance
  if (keyBalance !== null && keyBalance !== undefined) {
    return { source: 'key', amount: keyBalance, unlimitedNote: channel.unlimited }
  }
  const walletBalance = channel.wallet_balance
  if (walletBalance !== null && walletBalance !== undefined) {
    return { source: 'account_wallet', amount: walletBalance, unlimitedNote: channel.unlimited }
  }
  if (channel.unlimited) {
    return { source: 'unlimited', amount: null, unlimitedNote: false }
  }
  return { source: 'none', amount: null, unlimitedNote: false }
}

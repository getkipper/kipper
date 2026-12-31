import client from './client'

/**
 * Records a failed delivery in UTC. For Slack failures, emailed means the
 * mail server accepted the fallback message for at least one admin.
 */
export interface DeliveryFailure {
  time: string
  channel: 'slack' | 'email'
  reason: string
  emailed: boolean
}

/**
 * Describes the primary route. The reason explains why alerts stay
 * in the console when no route is available. A recorded failure appears
 * only if it matches the current route.
 */
export interface AlertDeliveryResponse {
  route: 'slack' | 'email' | 'nowhere'
  going_nowhere: boolean
  reason?: 'no_channel' | 'no_recipients'
  last_failure?: DeliveryFailure
}

/** Returns the cluster's alert route and failure status without exposing credentials. */
export async function getAlertDelivery(): Promise<AlertDeliveryResponse> {
  const { data } = await client.get<AlertDeliveryResponse>('/settings/alert-delivery')
  return data
}

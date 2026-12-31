import client from './client'

interface SlackSettingsResponse {
  webhook_url: string
}

/** Returns the masked webhook URL or an empty string if no URL could be read. */
export async function getSlackSettings(): Promise<SlackSettingsResponse> {
  const { data } = await client.get<SlackSettingsResponse>('/settings/slack')
  return data
}

/**
 * Posts once to the saved webhook. Success clears the recorded Slack failure.
 * The promise rejects if the webhook is missing or the test fails.
 */
export async function testSlackSettings(): Promise<void> {
  await client.post('/settings/slack/test')
}

/**
 * Saves the webhook and returns its masked URL. An empty string clears the URL.
 * The current mask preserves the URL. Other values ending in an asterisk are rejected.
 */
export async function updateSlackSettings(webhookUrl: string): Promise<SlackSettingsResponse> {
  const { data } = await client.put<SlackSettingsResponse>('/settings/slack', { webhook_url: webhookUrl })
  return data
}

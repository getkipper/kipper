import axios from 'axios'
import client from './client'

/** Describes enrollment and sign-in policy. Migration eligibility applies only to active devices. */
export interface TwoFactorStatus {
  state: 'absent' | 'pending' | 'active'
  min_age_days: number
  enrolled_at?: string
  eligible_at?: string
  eligible?: boolean
  required_at_sign_in?: boolean
}

/** Contains the same pending TOTP secret as a QR code URI and a manual entry key. */
export interface TwoFactorEnrollment {
  otpauth_uri: string
  secret: string
}

/**
 * Includes one-time recovery codes shown only at confirmation and
 * ISO 8601 timestamps for enrollment and migration eligibility.
 */
export interface TwoFactorConfirmation {
  status: string
  recovery_codes: string[]
  enrolled_at: string
  eligible_at: string
}

/** Returns the current user's enrollment state. Expired enrollments count as absent. */
export async function getTwoFactorStatus(): Promise<TwoFactorStatus> {
  const { data } = await client.get<TwoFactorStatus>('/auth/2fa/status')
  return data
}

/** Consumes a bootstrap code to start a 15-minute enrollment for the signed-in user. */
export async function enrollTwoFactor(bootstrapCode: string): Promise<TwoFactorEnrollment> {
  const { data } = await client.post<TwoFactorEnrollment>('/auth/2fa/enroll', {
    bootstrap_code: bootstrapCode,
  })
  return data
}

/** Activates the pending device and returns recovery codes once. A wrong code cancels enrollment. */
export async function confirmTwoFactor(code: string): Promise<TwoFactorConfirmation> {
  const { data } = await client.post<TwoFactorConfirmation>('/auth/2fa/confirm', { code })
  return data
}

/**
 * Replaces the current device using an app or recovery code.
 * This invalidates the old recovery codes and restarts the migration waiting period on confirmation.
 */
export async function resetTwoFactor(payload: { code?: string; recovery_code?: string }): Promise<TwoFactorEnrollment> {
  const { data } = await client.post<TwoFactorEnrollment>('/auth/2fa/reset', payload)
  return data
}

/** Authenticates setup requests before the user has a sign-in token. */
export interface Credentials {
  email: string
  password: string
}

const setupClient = axios.create({ baseURL: '/auth/2fa/setup' })

/** Reports whether local sign-ins require a code. This check is available before sign-in. */
export async function signInAsksForCode(): Promise<boolean> {
  const { data } = await setupClient.get<{ required: boolean }>('')
  return data.required
}

/** Checks the password and consumes a setup code to start a 15-minute enrollment before sign-in. */
export async function startTwoFactorSetup(credentials: Credentials, setupCode: string): Promise<TwoFactorEnrollment> {
  const { data } = await setupClient.post<TwoFactorEnrollment>('/enroll', { ...credentials, bootstrap_code: setupCode })
  return data
}

/**
 * Checks the password and recovery code, revokes local sessions,
 * and replaces the lost device with a pending enrollment.
 */
export async function recoverTwoFactorSetup(credentials: Credentials, recoveryCode: string): Promise<TwoFactorEnrollment> {
  const { data } = await setupClient.post<TwoFactorEnrollment>('/recover', { ...credentials, recovery_code: recoveryCode })
  return data
}

/**
 * Checks the password and new device code before sign-in.
 * Success returns recovery codes once.
 * A wrong device code cancels enrollment.
 */
export async function confirmTwoFactorSetup(credentials: Credentials, code: string): Promise<TwoFactorConfirmation> {
  const { data } = await setupClient.post<TwoFactorConfirmation>('/confirm', { ...credentials, code })
  return data
}

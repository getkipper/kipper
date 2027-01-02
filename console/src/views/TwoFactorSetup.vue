<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { RouterLink } from 'vue-router'
import { Check } from 'lucide-vue-next'
import NoticeCallout from '@/components/NoticeCallout.vue'
import RecoveryCodes from '@/components/RecoveryCodes.vue'
import TwoFactorEnrollment from '@/components/TwoFactorEnrollment.vue'
import {
  signInAsksForCode,
  startTwoFactorSetup,
  recoverTwoFactorSetup,
  confirmTwoFactorSetup,
  type TwoFactorEnrollment as Enrollment,
} from '@/api/twofa'

const loading = ref(true)
const required = ref(false)
const error = ref('')
const busy = ref(false)

const email = ref('')
const password = ref('')
const code = ref('')
const lostDevice = ref(false)

const enrollment = ref<Enrollment | null>(null)
const recoveryCodes = ref<string[]>([])

const credentials = computed(() => ({ email: email.value.trim(), password: password.value }))

function apiError(e: unknown, fallback: string): string {
  return (e as { response?: { data?: { error?: string } } }).response?.data?.error || fallback
}

async function start() {
  if (!email.value || !password.value || !code.value || busy.value) return
  busy.value = true
  error.value = ''
  try {
    const entered = code.value.trim().toUpperCase()
    enrollment.value = lostDevice.value
      ? await recoverTwoFactorSetup(credentials.value, entered)
      : await startTwoFactorSetup(credentials.value, entered)
    code.value = ''
  } catch (e: unknown) {
    error.value = apiError(e, 'The setup could not be started')
  } finally {
    busy.value = false
  }
}

async function confirm(deviceCode: string) {
  busy.value = true
  error.value = ''
  try {
    const result = await confirmTwoFactorSetup(credentials.value, deviceCode)
    recoveryCodes.value = result.recovery_codes
    password.value = ''
    enrollment.value = null
  } catch (e: unknown) {
    error.value = apiError(e, 'The code could not be confirmed')
    // Return to setup if credentials or the code were
    // rejected, or if enrollment is missing or expired.
    // Keep the form open for other errors.
    const status = (e as { response?: { status?: number } }).response?.status
    if (status && [403, 404, 410].includes(status)) enrollment.value = null
  } finally {
    busy.value = false
  }
}

onMounted(async () => {
  try {
    required.value = await signInAsksForCode()
  } catch {
    error.value = 'The sign-in settings could not be loaded. Reload the page to try again.'
  } finally {
    loading.value = false
  }
})
</script>

<template>
  <div class="flex min-h-screen items-center justify-center bg-slate-50 px-4 py-8 dark:bg-slate-950">
    <div class="w-full max-w-lg rounded-xl border border-slate-200 bg-white p-8 shadow-lg dark:border-slate-800 dark:bg-slate-900">
      <div class="mb-6 text-center">
        <img src="/logo.svg" alt="Kipper" class="mx-auto mb-4 h-10 w-10" />
        <h1 class="text-lg font-semibold text-slate-900 dark:text-slate-50">Set up your authenticator app</h1>
      </div>

      <NoticeCallout v-if="error" tone="danger" class="mb-4 px-4 py-3 text-sm text-red-700 dark:text-slate-300" role="alert">
        {{ error }}
      </NoticeCallout>

      <p v-if="loading" class="text-center text-sm text-slate-500">Loading...</p>

      <div v-else-if="recoveryCodes.length > 0" class="space-y-4">
        <p class="flex items-center gap-2 text-sm text-slate-600 dark:text-slate-400">
          <Check class="h-5 w-5 text-emerald-500" /> Your device is set up. Sign in with your password and the next code the app shows.
        </p>
        <RecoveryCodes :codes="recoveryCodes" />
        <RouterLink
          to="/login"
          class="block w-full rounded-lg bg-kipper-600 py-2.5 text-center text-sm font-medium text-white hover:bg-kipper-700"
        >Continue to sign-in</RouterLink>
        <p class="text-xs text-slate-500 dark:text-slate-400">
          If you started setup with <span class="font-mono">kip auth login</span>, run it again.
        </p>
      </div>

      <TwoFactorEnrollment v-else-if="enrollment" :enrollment="enrollment" :confirming="busy" @confirm="confirm" />

      <div v-else-if="!required" class="text-center text-sm text-slate-500 dark:text-slate-400">
        <p v-if="!error">This cluster does not ask for a code at sign-in.</p>
        <RouterLink to="/login" class="mt-4 inline-block text-kipper-600 underline underline-offset-2 dark:text-kipper-400">Back to sign-in</RouterLink>
      </div>

      <form v-else class="space-y-4" @submit.prevent="start">
        <p class="text-sm text-slate-600 dark:text-slate-400">
          <template v-if="lostDevice">
            Use a recovery code to set up a replacement device. If you don’t have a recovery code, ask an admin to run
            <span class="font-mono text-xs">kip 2fa remove</span> and then
            <span class="font-mono text-xs">kip 2fa bootstrap</span> for your email.
          </template>
          <template v-else>
            To sign in to this cluster with a password, you need a code from an authenticator app. Ask an admin to run
            <span class="font-mono text-xs">kip 2fa bootstrap</span> for your email address. Enter the setup code within 15 minutes.
          </template>
        </p>
        <div>
          <label for="setup-email" class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">Email</label>
          <input
            id="setup-email"
            v-model="email"
            type="email"
            autocomplete="username"
            class="block w-full rounded-md border border-slate-300 bg-white px-3 py-2 text-sm focus:border-kipper-500 focus:outline-hidden dark:border-slate-600 dark:bg-slate-800 dark:text-slate-50"
          />
        </div>
        <div>
          <label for="setup-password" class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">Password</label>
          <input
            id="setup-password"
            v-model="password"
            type="password"
            autocomplete="current-password"
            class="block w-full rounded-md border border-slate-300 bg-white px-3 py-2 text-sm focus:border-kipper-500 focus:outline-hidden dark:border-slate-600 dark:bg-slate-800 dark:text-slate-50"
          />
        </div>
        <div>
          <label for="setup-code" class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">{{ lostDevice ? 'Recovery code' : 'Setup code' }}</label>
          <input
            id="setup-code"
            v-model="code"
            autocomplete="off"
            :placeholder="lostDevice ? '' : 'XXXX-XXXX-XXXX-XXXX'"
            class="block w-full rounded-md border border-slate-300 bg-white px-3 py-2 font-mono text-sm uppercase placeholder-slate-400 focus:border-kipper-500 focus:outline-hidden dark:border-slate-600 dark:bg-slate-800 dark:text-slate-50"
          />
        </div>
        <button
          type="submit"
          :disabled="busy || !email || !password || !code"
          class="w-full rounded-lg bg-kipper-600 py-2.5 text-sm font-medium text-white hover:bg-kipper-700 disabled:opacity-50"
        >
          {{ busy ? 'Checking...' : 'Continue' }}
        </button>
        <div class="flex justify-between text-xs">
          <button type="button" class="text-kipper-600 underline underline-offset-2 dark:text-kipper-400" @click="lostDevice = !lostDevice; code = ''; error = ''">
            {{ lostDevice ? 'I have a setup code' : 'I lost my device' }}
          </button>
          <RouterLink to="/login" class="text-slate-500 underline underline-offset-2">Back to sign-in</RouterLink>
        </div>
      </form>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, onMounted } from 'vue'
import QRCode from 'qrcode'
import type { TwoFactorEnrollment } from '@/api/twofa'

const props = defineProps<{ enrollment: TwoFactorEnrollment; confirming: boolean }>()
const emit = defineEmits<{ confirm: [code: string] }>()

const code = ref('')
const qrCanvas = ref<HTMLCanvasElement | null>(null)

function confirm() {
  if (code.value.length === 6) emit('confirm', code.value.trim())
}

onMounted(async () => {
  if (!qrCanvas.value) return
  try {
    await QRCode.toCanvas(qrCanvas.value, props.enrollment.otpauth_uri, { width: 192, margin: 1 })
  } catch {
    // Users can still enter the secret manually if the QR code fails to render.
  }
})
</script>

<template>
  <div class="space-y-4">
    <p class="text-sm text-slate-600 dark:text-slate-400">
      Scan the QR code with your authenticator app (or enter the secret manually), then confirm with the first code it shows.
    </p>
    <div class="flex flex-wrap items-start gap-6">
      <canvas ref="qrCanvas" class="rounded-lg border border-slate-200 dark:border-slate-700" />
      <div class="space-y-3">
        <div>
          <p class="mb-1 text-xs font-medium text-slate-500 dark:text-slate-400">Manual entry secret</p>
          <code class="break-all rounded-sm bg-slate-100 px-2 py-1 font-mono text-xs text-slate-700 dark:bg-slate-800 dark:text-slate-300">{{ enrollment.secret }}</code>
        </div>
        <div class="flex gap-3">
          <input
            v-model="code"
            placeholder="6-digit code"
            aria-label="6-digit code"
            inputmode="numeric"
            autocomplete="one-time-code"
            maxlength="6"
            class="w-36 rounded-lg border border-slate-300 bg-white px-3 py-2 font-mono text-sm dark:border-slate-700 dark:bg-slate-800 dark:text-slate-50"
            @keyup.enter="confirm"
          />
          <button
            @click="confirm"
            :disabled="confirming || code.length !== 6"
            class="rounded-lg bg-kipper-600 px-4 py-2 text-sm font-semibold text-white hover:bg-kipper-700 disabled:opacity-40"
          >
            {{ confirming ? 'Confirming...' : 'Confirm' }}
          </button>
        </div>
        <p class="text-xs text-slate-400 dark:text-slate-500">Enter the current code from your app. Setup expires after 15 minutes, and an incorrect code cancels it.</p>
      </div>
    </div>
  </div>
</template>

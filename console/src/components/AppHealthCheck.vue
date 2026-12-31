<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { HeartPulse } from 'lucide-vue-next'
import SaveButton from '@/components/SaveButton.vue'
import { useToast } from '@/composables/useToast'
import * as api from '@/api/apps'

const props = defineProps<{ project: string; appName: string; canWrite: boolean }>()
const toast = useToast()

const type = ref<api.HealthCheckType>('auto')
const path = ref('')
const port = ref('')
const startup = ref('')
const timeout = ref('')
const livenessPath = ref('')
const savedLivenessPath = ref('')
const savedStartup = ref(0)
const status = ref<api.HealthCheckStatus | null>(null)
const saving = ref(false)
const loaded = ref(false)
const readError = ref('')

const inputClass = 'w-full rounded-md border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 placeholder-slate-400 focus:border-kipper-500 focus:outline-hidden dark:border-slate-600 dark:bg-slate-900 dark:text-slate-50 dark:placeholder-slate-500'

const current = computed(() => {
  const s = status.value
  if (!s) return ''
  const check = s.type === 'http' ? `HTTP check of ${s.path} on port ${s.port}` : s.type === 'tcp' ? `port check on ${s.port}` : 'no check'
  switch (s.source) {
    case 'inferred':
      return s.type === 'tcp'
        ? `Automatic: port check on ${s.port}, chosen because the port accepted connections.`
        : 'Automatic: no check. A pod running for at least 10 minutes refused connections on the app port. Kipper will check again on the next rollout.'
    case 'pending':
      return 'Automatic: no check yet. On the next rollout, Kipper will test whether running pods accept connections on the app port.'
    case 'applying':
      return `Saved, but not applied to new pods yet: ${check}. Check the app panel for rollout details.`
    case 'building':
      return `Until the first build is deployed: ${check}.`
    default:
      return `In use: ${check}.`
  }
})

const dropsLongerStartup = computed(() => type.value === 'auto' && savedStartup.value > 300 && !!livenessPath.value.trim())

async function load() {
  // Saving replaces all readiness settings, so the form needs the current values first.
  try {
    const data = await api.fetchHealthCheck(props.project, props.appName)
    type.value = data.health.type
    path.value = data.health.path ?? ''
    port.value = data.health.port ? String(data.health.port) : ''
    startup.value = data.health.startup_timeout_seconds ? String(data.health.startup_timeout_seconds) : ''
    timeout.value = data.health.timeout_seconds ? String(data.health.timeout_seconds) : ''
    livenessPath.value = data.health.liveness_path ?? ''
    savedLivenessPath.value = livenessPath.value
    savedStartup.value = data.health.startup_timeout_seconds ?? 0
    status.value = data.status
    loaded.value = true
    readError.value = ''
  } catch {
    status.value = null
    loaded.value = false
    readError.value = 'The current health check could not be read. Reload before editing it.'
  }
}

function body(): api.HealthCheck {
  const out: api.HealthCheck = { type: type.value }
  // Omit an unchanged path so a readiness edit preserves concurrent liveness changes.
  if (livenessPath.value.trim() !== savedLivenessPath.value) out.liveness_path = livenessPath.value.trim()
  if (type.value === 'auto') return out
  if (type.value === 'http') out.path = path.value.trim()
  if (type.value !== 'none' && port.value) out.port = Number(port.value)
  if (type.value !== 'none' && timeout.value) out.timeout_seconds = Number(timeout.value)
  if (startup.value) out.startup_timeout_seconds = Number(startup.value)
  return out
}

async function save() {
  saving.value = true
  try {
    await api.updateHealthCheck(props.project, props.appName, body())
    toast.success('Health check settings saved')
    await load()
  } catch (e) {
    const detail = (e as { response?: { data?: { error?: string } } })?.response?.data?.error
    toast.error(detail || 'Failed to save the health check')
  } finally {
    saving.value = false
  }
}

onMounted(load)
</script>

<template>
  <div class="rounded-lg border border-slate-200 bg-slate-50 p-4 dark:border-slate-700 dark:bg-slate-800">
    <div class="mb-3 flex items-center gap-3">
      <HeartPulse class="h-5 w-5 text-kipper-500" :stroke-width="1.75" />
      <div>
        <p class="text-sm font-medium text-slate-900 dark:text-slate-50">Health check</p>
        <p class="text-xs text-slate-500 dark:text-slate-400">Readiness controls when a pod receives traffic. Liveness controls when to restart the app container.</p>
      </div>
    </div>
    <div class="space-y-3">
      <div>
        <label class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">Check type</label>
        <select v-model="type" data-testid="health-type" :disabled="!canWrite" :class="inputClass">
          <option value="auto">Automatic</option>
          <option value="tcp">Port check (TCP)</option>
          <option value="http">HTTP check</option>
          <option value="none">None (disable readiness checks)</option>
        </select>
      </div>
      <div v-if="type === 'http'">
        <label class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">Path</label>
        <input v-model="path" data-testid="health-path" type="text" placeholder="/actuator/health/readiness" :disabled="!canWrite" :class="inputClass" />
        <p class="mt-1 text-[10px] text-slate-400 dark:text-slate-500">Must return HTTP 200-399 when the app is ready</p>
      </div>
      <div v-if="type === 'http' || type === 'tcp'">
        <label class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">Port</label>
        <input v-model="port" data-testid="health-port" type="number" placeholder="the app port" :disabled="!canWrite" :class="inputClass" />
      </div>
      <div v-if="type === 'http' || type === 'tcp'">
        <label class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">Check timeout (seconds)</label>
        <input v-model="timeout" data-testid="health-timeout" type="number" placeholder="2" :disabled="!canWrite" :class="inputClass" />
      </div>
      <div v-if="type !== 'auto'">
        <label class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">Startup timeout (seconds)</label>
        <input v-model="startup" data-testid="health-startup" type="number" placeholder="300" :disabled="!canWrite" :class="inputClass" />
        <p class="mt-1 text-[10px] text-slate-400 dark:text-slate-500">Time allowed for a new pod to become ready, including image downloads. After this, it is reported as stuck.</p>
      </div>
      <div>
        <label class="mb-1 block text-xs font-medium text-slate-600 dark:text-slate-400">Liveness path (optional)</label>
        <input v-model="livenessPath" data-testid="health-liveness-path" type="text" placeholder="/livez" :disabled="!canWrite" :class="inputClass" />
        <p class="mt-1 text-[10px] text-slate-400 dark:text-slate-500">Kipper checks this path on the app port. Each container has at least 300 seconds to return HTTP 200-399 for the first time, or longer if you set a higher startup timeout. After that, about a minute of failed checks triggers a restart. Leave the path empty to turn off the check.</p>
        <p class="mt-1 text-[10px] text-amber-700 dark:text-amber-400">The path must check only the process itself, never a database or another service. Otherwise, a dependency outage can restart a healthy app.</p>
        <p v-if="dropsLongerStartup" data-testid="health-startup-dropped" class="mt-1 text-[10px] text-amber-700 dark:text-amber-400">Switching to Automatic removes your startup timeout of {{ savedStartup }} seconds. Each container then has 300 seconds to pass the liveness check before Kipper restarts it.</p>
      </div>
      <p v-if="readError" class="text-xs text-amber-700 dark:text-amber-400">{{ readError }}</p>
      <p v-if="current" data-testid="health-current" class="text-xs text-slate-600 dark:text-slate-400">{{ current }}</p>
      <div v-if="canWrite && loaded" class="flex items-center justify-end gap-3">
        <span class="text-[10px] text-slate-400 dark:text-slate-500">Changing the check triggers a rolling restart.<template v-if="!livenessPath.trim()"> Changing only the startup timeout leaves pods running.</template></span>
        <SaveButton data-testid="health-save" :saving="saving" label="Save health check" @click="save" />
      </div>
    </div>
  </div>
</template>

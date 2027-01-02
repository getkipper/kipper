<script setup lang="ts">
import { ref } from 'vue'
import { Copy, Check, KeyRound } from 'lucide-vue-next'

const props = defineProps<{ codes: string[] }>()

const copied = ref(false)

async function copyAll() {
  await navigator.clipboard.writeText(props.codes.join('\n'))
  copied.value = true
  setTimeout(() => { copied.value = false }, 2000)
}
</script>

<template>
  <div class="rounded-lg border border-kipper-200 bg-kipper-50 p-4 dark:border-kipper-800 dark:bg-kipper-950/30">
    <div class="mb-2 flex items-center gap-2">
      <KeyRound class="h-4 w-4 text-kipper-600 dark:text-kipper-400" :stroke-width="1.75" />
      <p class="text-sm font-semibold text-slate-900 dark:text-slate-50">Save your recovery codes now</p>
    </div>
    <p class="mb-3 text-xs text-slate-600 dark:text-slate-400">
      If you lose your device, use a recovery code to set up a replacement. Each code works once. These codes appear only once.
    </p>
    <div class="grid grid-cols-1 gap-1 sm:grid-cols-2">
      <code v-for="code in codes" :key="code" class="rounded-sm bg-white px-2 py-1 text-center font-mono text-xs text-slate-700 dark:bg-slate-800 dark:text-slate-300">{{ code }}</code>
    </div>
    <button
      @click="copyAll"
      class="mt-3 inline-flex items-center gap-1.5 rounded-lg border border-kipper-300 px-3 py-1.5 text-xs font-medium text-kipper-700 hover:bg-kipper-100 dark:border-kipper-700 dark:text-kipper-300 dark:hover:bg-kipper-900/40"
    >
      <Check v-if="copied" class="h-3.5 w-3.5" />
      <Copy v-else class="h-3.5 w-3.5" :stroke-width="1.75" />
      {{ copied ? 'Copied' : 'Copy all' }}
    </button>
  </div>
</template>

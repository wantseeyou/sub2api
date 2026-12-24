<template>
  <div class="border-t border-gray-200 pt-4 dark:border-dark-400">
    <div class="flex items-center justify-between gap-4">
      <label class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('admin.groups.codexClientOnly.title') }}</label>
      <Toggle :model-value="enabled" :data-testid="`${idPrefix}-codex-cli-only`"
        :aria-label="t('admin.groups.codexClientOnly.title')" @update:model-value="emit('update:enabled', $event)" />
    </div>
    <p class="input-hint">{{ t('admin.groups.codexClientOnly.hint') }}</p>
    <div v-if="enabled" class="mt-4 space-y-4">
      <div>
        <label :for="`${idPrefix}-codex-policy-mode`" class="input-label">{{ t('admin.groups.codexClientOnly.ruleSource') }}</label>
        <select :id="`${idPrefix}-codex-policy-mode`" :data-testid="`${idPrefix}-codex-policy-mode`" class="input"
          :value="modelValue.mode ?? 'inherit'" @change="updatePolicy({ mode: ($event.target as HTMLSelectElement).value as 'inherit' | 'override' })">
          <option value="inherit">{{ t('admin.groups.codexClientOnly.inherit') }}</option>
          <option value="override">{{ t('admin.groups.codexClientOnly.override') }}</option>
        </select>
      </div>
      <div v-if="modelValue.mode !== 'override'" class="rounded-lg bg-gray-50 p-3 text-sm dark:bg-dark-800" :data-testid="`${idPrefix}-codex-inherited-rules`">
        <dl v-if="defaults" class="space-y-2">
          <div class="flex justify-between gap-4"><dt>{{ t('admin.groups.codexClientOnly.minCliVersion') }}</dt><dd class="font-mono">{{ defaults.min_cli_version || t('admin.groups.codexClientOnly.noMinimum') }}</dd></div>
          <div class="flex justify-between gap-4"><dt>{{ t('admin.groups.codexClientOnly.minDesktopVersion') }}</dt><dd class="font-mono">{{ defaults.min_desktop_version || t('admin.groups.codexClientOnly.noMinimum') }}</dd></div>
          <div class="flex justify-between gap-4"><dt>{{ t('admin.groups.codexClientOnly.allowAppServer') }}</dt><dd>{{ t(defaults.allow_app_server_clients ? 'common.enabled' : 'common.disabled') }}</dd></div>
        </dl>
        <p v-else class="text-gray-500">{{ t('admin.groups.codexClientOnly.defaultsUnavailable') }}</p>
        <p class="input-hint mt-3">{{ t('admin.groups.codexClientOnly.inheritHint') }}</p>
      </div>
      <CodexClientVersionFields v-else :model-value="modelValue" :id-prefix="idPrefix" @update:model-value="updatePolicy($event)" />
      <p class="input-hint">{{ t('admin.groups.codexClientOnly.sharedRulesHint') }}</p>
    </div>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import Toggle from '@/components/common/Toggle.vue'
import CodexClientVersionFields from './CodexClientVersionFields.vue'
import type { CodexClientDefaults, GroupCodexClientPolicy } from '@/types'

const props = defineProps<{
  enabled: boolean
  modelValue: GroupCodexClientPolicy
  idPrefix: string
  defaults?: CodexClientDefaults | null
}>()
const emit = defineEmits<{
  'update:enabled': [value: boolean]
  'update:modelValue': [value: GroupCodexClientPolicy]
}>()
const { t } = useI18n()

// updatePolicy 切换继承来源时保留本组草稿，避免用户切回覆盖后丢失自己的设置。
function updatePolicy(value: Partial<GroupCodexClientPolicy>): void {
  emit('update:modelValue', { ...props.modelValue, ...value })
}
</script>

<template>
  <div class="space-y-4">
    <div class="grid gap-4 sm:grid-cols-2">
      <div>
        <label :for="`${idPrefix}-codex-min-cli-version`" class="input-label">{{ t('admin.groups.codexClientOnly.minCliVersion') }}</label>
        <input :id="`${idPrefix}-codex-min-cli-version`" :data-testid="`${idPrefix}-codex-min-cli-version`"
          :value="modelValue.min_cli_version" class="input font-mono" type="text" placeholder="0.178.0"
          @input="updatePolicy({ min_cli_version: ($event.target as HTMLInputElement).value })" />
        <p class="input-hint">{{ t('admin.groups.codexClientOnly.minCliVersionHint') }}</p>
      </div>
      <div>
        <label :for="`${idPrefix}-codex-min-desktop-version`" class="input-label">{{ t('admin.groups.codexClientOnly.minDesktopVersion') }}</label>
        <input :id="`${idPrefix}-codex-min-desktop-version`" :data-testid="`${idPrefix}-codex-min-desktop-version`"
          :value="modelValue.min_desktop_version" class="input font-mono" type="text" placeholder="26.1223.1"
          @input="updatePolicy({ min_desktop_version: ($event.target as HTMLInputElement).value })" />
        <p class="input-hint">{{ t('admin.groups.codexClientOnly.minDesktopVersionHint') }}</p>
      </div>
    </div>
    <div class="flex items-center justify-between gap-4">
      <div>
        <label class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('admin.groups.codexClientOnly.allowAppServer') }}</label>
        <p class="input-hint">{{ t('admin.groups.codexClientOnly.allowAppServerHint') }}</p>
      </div>
      <Toggle :model-value="modelValue.allow_app_server_clients" :data-testid="`${idPrefix}-codex-allow-app-server`"
        :aria-label="t('admin.groups.codexClientOnly.allowAppServer')" @update:model-value="updatePolicy({ allow_app_server_clients: $event })" />
    </div>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import Toggle from '@/components/common/Toggle.vue'
import type { CodexClientDefaults } from '@/types'

const props = defineProps<{ modelValue: CodexClientDefaults; idPrefix: string }>()
const emit = defineEmits<{ 'update:modelValue': [value: CodexClientDefaults] }>()
const { t } = useI18n()

// updatePolicy 让统一默认和独立覆盖使用相同编辑字段，保留未修改的规则。
function updatePolicy(value: Partial<CodexClientDefaults>): void {
  emit('update:modelValue', { ...props.modelValue, ...value })
}
</script>

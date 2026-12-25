<template>
  <button v-permission="'settings.update'" class="btn btn-secondary" :disabled="loading" @click="open">
    {{ t('admin.settings.registration.groupSettings') }}
  </button>
  <BaseDialog :show="visible" :title="t('admin.settings.registration.groupSettings')" @close="visible = false">
    <div class="flex items-center justify-between gap-4">
      <div>
        <h4 class="font-medium text-gray-900 dark:text-white">{{ t('admin.settings.registration.chooseGroup') }}</h4>
        <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.settings.registration.chooseGroupHint') }}</p>
      </div>
      <Toggle v-model="enabled" :aria-label="t('admin.settings.registration.chooseGroup')" />
    </div>
    <template v-if="enabled">
      <div class="mt-4 max-h-60 divide-y divide-gray-100 overflow-y-auto rounded-xl border border-gray-200 dark:divide-dark-700 dark:border-dark-600">
        <label v-for="group in groups" :key="group.id" class="flex cursor-pointer items-center gap-3 px-4 py-3 text-sm hover:bg-gray-50 dark:hover:bg-dark-700">
          <input v-model="selected" type="checkbox" :value="group.id" class="h-4 w-4 shrink-0 rounded border-gray-300 text-primary-600 dark:border-dark-500 dark:bg-dark-800" />
          <span class="min-w-0 flex-1 break-words text-gray-900 dark:text-white">{{ group.name }}</span>
          <span v-if="group.is_exclusive" class="shrink-0 rounded-md bg-primary-50 px-2 py-0.5 text-xs text-primary-700 dark:bg-primary-900/30 dark:text-primary-300">{{ t('admin.settings.registration.exclusive') }}</span>
        </label>
        <p v-if="!groups.length" class="p-4 text-center text-sm text-gray-500">{{ t('admin.settings.registration.noGroups') }}</p>
      </div>
      <div class="mt-6 flex items-center justify-between gap-4">
        <div>
          <h4 class="font-medium text-gray-900 dark:text-white">{{ t('admin.settings.registration.autoActivate') }}</h4>
          <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.settings.registration.autoActivateHint') }}</p>
          <p v-if="!automatic" class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.settings.registration.approvalHint') }}</p>
        </div>
        <Toggle v-model="automatic" :aria-label="t('admin.settings.registration.autoActivate')" />
      </div>
    </template>
    <template #footer>
      <button class="btn btn-secondary" @click="visible = false">{{ t('common.cancel') }}</button>
      <button class="btn btn-primary" :disabled="saving || (enabled && !selected.length)" @click="save">{{ t('common.save') }}</button>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { adminAPI } from '@/api/admin'
import { useAppStore } from '@/stores/app'
import type { AdminGroup } from '@/types'
import { extractApiErrorMessage } from '@/utils/apiError'
import Toggle from '@/components/common/Toggle.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'

const { t } = useI18n()
const app = useAppStore()
const visible = ref(false)
const loading = ref(false)
const saving = ref(false)
const enabled = ref(false)
const automatic = ref(false)
const selected = ref<number[]>([])
const groups = ref<AdminGroup[]>([])

// 每次打开都重新核对有效组，避免保存已删除的选项。
async function open() {
  loading.value = true
  try {
    const [settings, active] = await Promise.all([adminAPI.settings.getSettings(), adminAPI.groups.getAll()])
    groups.value = active.filter(g => g.status === 'active' && g.subscription_type === 'standard')
    const ids = new Set(settings.registration_group_ids)
    selected.value = groups.value.filter(g => ids.has(g.id)).map(g => g.id)
    enabled.value = !!settings.registration_group_enabled
    automatic.value = !!settings.registration_auto_activate
    visible.value = true
  } catch (error) {
    app.showError(extractApiErrorMessage(error, t('admin.settings.failedToLoad')))
  } finally {
    loading.value = false
  }
}

// 仅提交注册选组相关字段，不覆盖其他管理员的通用设置。
async function save() {
  saving.value = true
  try {
    await adminAPI.settings.updateSettings({
      registration_group_enabled: enabled.value,
      registration_auto_activate: enabled.value && automatic.value,
      registration_group_ids: selected.value
    })
    visible.value = false
    await app.fetchPublicSettings(true)
    app.showSuccess(t('admin.settings.settingsSaved'))
  } catch (error) {
    app.showError(extractApiErrorMessage(error, t('admin.settings.failedToSave')))
  } finally {
    saving.value = false
  }
}
</script>

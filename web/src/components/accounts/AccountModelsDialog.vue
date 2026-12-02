<script setup lang="ts">
import { ref, watch } from 'vue'
import type { Account } from '@/api/client'
import { modelCount } from '@/lib/models'
import BaseDialog from '@/components/BaseDialog.vue'
import InfoPopover from '@/components/InfoPopover.vue'
import AccountModels from './AccountModels.vue'

// 账号能用的模型：账号列表的模型数、额度弹窗和账号详情底部的"全部模型"打开。account 为空时关闭。
const account = defineModel<Account | null>('account', { required: true })

// 关闭时保留最后显示的账号，淡出动画里不变空。
const shown = ref<Account | null>(null)
watch(account, (a) => a && (shown.value = a), { immediate: true })
</script>

<template>
  <BaseDialog :open="!!account" size="lg" @update:open="(v) => !v && (account = null)">
    <template #title>
      <span class="inline-flex items-center gap-0.5">
        模型
        <InfoPopover label="模型">
          <p>按客户端里填的名字列出，和对外模型列表一致。分档的模型填家族名时按思考参数或默认档位选档，也能直接填带档位的名字，如 gemini-4-neon-high。</p>
          <p>额度用完、冷却中的模型到恢复前不选这个账号，由其它账号接。</p>
        </InfoPopover>
      </span>
    </template>
    <template v-if="shown" #description>
      <span class="wrap-anywhere">{{ shown.email }}</span> · 共 {{ modelCount(shown.models) }} 个
    </template>
    <div v-if="shown" class="overflow-hidden rounded-lg border">
      <AccountModels :account="shown" />
    </div>
  </BaseDialog>
</template>

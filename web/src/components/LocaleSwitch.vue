<script setup lang="ts">
import { computed } from 'vue'
import { LANGUAGES, setLocale, useLocale } from '../i18n'
import UmIcon from './UmIcon.vue'

/**
 * 语言切换:放在后台顶部栏右上角(登录页也放一个,便于首次访问时切换)。
 * 显示当前语言的自称(简体中文 / English),下拉里标出当前项为禁用态。
 */
withDefaults(
  defineProps<{
    variant?: 'light' | 'dark'
  }>(),
  {
    variant: 'light',
  },
)

const { locale } = useLocale()
const current = computed(() => LANGUAGES.find((l) => l.code === locale.value) ?? LANGUAGES[0])

// el-dropdown 的 command 是宽类型(string | number | object),这里收窄后再切。
function onSelect(code: unknown) {
  if (code === 'zh-CN' || code === 'en-US') setLocale(code)
}
</script>

<template>
  <el-dropdown trigger="click" @command="onSelect">
    <button
      type="button"
      class="locale-switch"
      :class="{ 'is-dark': variant === 'dark' }"
      :title="`Language: ${current.label}`"
    >
      <UmIcon name="globe" :size="14" />
      <span>{{ current.label }}</span>
      <i class="caret" />
    </button>
    <template #dropdown>
      <el-dropdown-menu>
        <el-dropdown-item
          v-for="l in LANGUAGES"
          :key="l.code"
          :command="l.code"
          :disabled="l.code === locale"
        >
          {{ l.label }}
        </el-dropdown-item>
      </el-dropdown-menu>
    </template>
  </el-dropdown>
</template>

<style scoped>
.locale-switch {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 32px;
  padding: 0 11px;
  border-radius: 8px;
  border: 1px solid var(--um-border);
  background: #ffffff;
  font-family: inherit;
  font-size: 12.5px;
  font-weight: 500;
  color: var(--um-text-body);
  cursor: pointer;
  outline: none;
  transition: background-color 0.15s ease, border-color 0.15s ease, color 0.15s ease;
}
.locale-switch:hover {
  border-color: #cbd5e1;
  background: #f8fafc;
  color: var(--el-color-primary);
}
.locale-switch.is-dark {
  background: rgba(15, 23, 42, 0.55);
  border-color: rgba(255, 255, 255, 0.16);
  color: #e2e8f0;
}
.locale-switch.is-dark:hover {
  background: rgba(255, 255, 255, 0.15);
  border-color: rgba(255, 255, 255, 0.28);
  color: #ffffff;
}
/* 下拉箭头用 CSS 画:不引 @element-plus/icons-vue(它只是 element-plus 的传递依赖) */
.caret {
  width: 0;
  height: 0;
  margin-left: 1px;
  border-left: 3.5px solid transparent;
  border-right: 3.5px solid transparent;
  border-top: 4px solid currentColor;
  opacity: 0.7;
}
</style>

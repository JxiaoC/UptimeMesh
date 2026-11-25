<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { ElMessage } from 'element-plus'
import { http, TOKEN_KEY } from '../api/http'
import LocaleSwitch from '../components/LocaleSwitch.vue'
import UmIcon from '../components/UmIcon.vue'

const { t } = useI18n()
const router = useRouter()
const mode = ref<'login' | 'init'>('login')
const form = ref({ username: '', password: '' })
const loading = ref(false)

// 进入登录页时探测是否已初始化管理员
http.get('/auth/status').then((data: any) => {
  if (!data.initialized) mode.value = 'init'
}).catch(() => {})

async function submit() {
  if (!form.value.username || form.value.password.length < 6) {
    ElMessage.warning(t('login.invalid'))
    return
  }
  loading.value = true
  try {
    const data: any = await http.post(mode.value === 'init' ? '/auth/init' : '/auth/login', form.value)
    localStorage.setItem(TOKEN_KEY, data.token)
    await router.push({ name: 'overview' })
  } catch {
    /* 拦截器已提示 */
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <div class="login-wrap">
    <div class="bg-grid" aria-hidden="true" />
    <div class="bg-orb orb-blue" aria-hidden="true" />
    <div class="bg-orb orb-emerald" aria-hidden="true" />

    <!-- 登录页没有顶部栏,单独在右上角放一个语言切换:首次访问就能选语言 -->
    <div class="locale-corner"><LocaleSwitch variant="dark" /></div>

    <div class="login-card">
      <div class="login-brand">
        <div class="login-logo">
          <img src="/uptimemesh-mark.svg" alt="UptimeMesh" />
        </div>
        <div class="login-brand-meta">
          <div class="login-brand-row">
            <h1>{{ t('app.brand') }}</h1>
            <span class="mode-badge" :class="{ 'is-init': mode === 'init' }">
              {{ t(mode === 'init' ? 'login.titleInit' : 'login.titleLogin') }}
            </span>
          </div>
          <p class="login-subtitle">{{ t('app.subtitle') }}</p>
        </div>
      </div>

      <div v-if="mode === 'init'" class="init-banner">
        <UmIcon name="shield" :size="16" />
        <span>{{ t('login.initHint') }}</span>
      </div>

      <el-form class="login-form" @submit.prevent="submit">
        <el-form-item>
          <el-input
            v-model="form.username"
            size="large"
            :placeholder="t('login.username')"
            autocomplete="username"
          >
            <template #prefix>
              <UmIcon name="user" :size="16" />
            </template>
          </el-input>
        </el-form-item>
        <el-form-item>
          <el-input
            v-model="form.password"
            size="large"
            type="password"
            show-password
            :placeholder="t('login.password')"
            @keyup.enter="submit"
          >
            <template #prefix>
              <UmIcon name="lock" :size="16" />
            </template>
          </el-input>
        </el-form-item>
        <el-button
          type="primary"
          size="large"
          class="login-submit"
          :loading="loading"
          @click="submit"
        >
          {{ t(mode === 'init' ? 'login.submitInit' : 'login.submitLogin') }}
        </el-button>
      </el-form>
    </div>
  </div>
</template>

<style scoped>
.login-wrap {
  position: relative;
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
  overflow: hidden;
  background: radial-gradient(circle at 20% 20%, #13284c 0%, #091224 55%, #060b16 100%);
}

.bg-grid {
  position: absolute;
  inset: 0;
  background-image: linear-gradient(rgba(148, 163, 184, 0.06) 1px, transparent 1px),
    linear-gradient(90deg, rgba(148, 163, 184, 0.06) 1px, transparent 1px);
  background-size: 36px 36px;
  mask-image: radial-gradient(ellipse at center, rgba(0, 0, 0, 0.85) 20%, transparent 75%);
  pointer-events: none;
}

.bg-orb {
  position: absolute;
  border-radius: 50%;
  filter: blur(80px);
  pointer-events: none;
  opacity: 0.35;
}
.orb-blue {
  width: 380px;
  height: 380px;
  top: -80px;
  left: 14%;
  background: #2563eb;
}
.orb-emerald {
  width: 320px;
  height: 320px;
  bottom: -70px;
  right: 16%;
  background: #10b981;
  opacity: 0.22;
}

.locale-corner {
  position: fixed;
  top: 20px;
  right: 24px;
  z-index: 5;
}

.login-card {
  position: relative;
  z-index: 2;
  width: 100%;
  max-width: 416px;
  padding: 34px 32px 30px;
  border-radius: 18px;
  background: rgba(255, 255, 255, 0.98);
  border: 1px solid rgba(255, 255, 255, 0.7);
  box-shadow: 0 24px 60px -12px rgba(2, 6, 23, 0.55), 0 0 0 1px rgba(148, 163, 184, 0.15);
}

.login-brand {
  display: flex;
  align-items: center;
  gap: 14px;
  margin-bottom: 24px;
}

.login-logo {
  width: 48px;
  height: 48px;
  border-radius: 13px;
  background: linear-gradient(145deg, #0b182e 0%, #163358 100%);
  box-shadow: 0 6px 16px rgba(15, 23, 42, 0.22);
  display: flex;
  align-items: center;
  justify-content: center;
  flex: none;
}
.login-logo img {
  width: 30px;
  height: 30px;
  display: block;
}

.login-brand-meta {
  min-width: 0;
}

.login-brand-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.login-brand-row h1 {
  margin: 0;
  font-size: 21px;
  font-weight: 700;
  letter-spacing: -0.02em;
  color: var(--um-text-strong);
}

.mode-badge {
  display: inline-flex;
  align-items: center;
  height: 22px;
  padding: 0 8px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
  background: #eff6ff;
  color: #2563eb;
  border: 1px solid #dbeafe;
}
.mode-badge.is-init {
  background: #ecfdf5;
  color: #059669;
  border-color: #a7f3d0;
}

.login-subtitle {
  margin: 4px 0 0;
  font-size: 13px;
  color: var(--um-text-muted);
}

.init-banner {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 12px;
  margin-bottom: 18px;
  border-radius: 10px;
  background: #eff6ff;
  border: 1px solid #dbeafe;
  color: #1e40af;
  font-size: 12.5px;
  line-height: 1.5;
}

.login-form :deep(.el-form-item) {
  margin-bottom: 16px;
}

.login-submit {
  width: 100%;
  margin-top: 6px;
  height: 42px;
  font-size: 14.5px;
  font-weight: 600;
  letter-spacing: 0.02em;
  border-radius: 10px;
}
</style>

<script setup lang="ts">
import { watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useSessionStore } from './stores/session'
import { useNotificationStore } from './stores/notifications'
import AuthDialog from './components/AuthDialog.vue'
import { errorMessage } from './api/client'
const session = useSessionStore(), notifications = useNotificationStore(), route = useRoute(), router = useRouter()
// 服务端没能结束会话时保持登录、说明原因，让用户稍后再退一次。
async function logout() {
  if (session.publishing) { session.notify('请等待当前发布完成'); return }
  try { await session.logout(); session.notify('已退出登录') }
  catch (error) { session.notify(`退出失败：${errorMessage(error)}`) }
}
watch(() => session.token, token => { if (!token && route.meta.auth) void router.replace('/') })
// 登录、退出、换账号时重置通知：登录后查未读数并连接推送，推送没连上时定时查。
// data-live 标出推送是否连着，方便测试和排查。
watch(() => session.user?.id, id => notifications.watchSession(!!id), { immediate: true })
</script>

<template>
  <aside class="sidebar">
    <RouterLink class="brand" to="/" aria-label="GoStream 首页"><span class="brand-icon">▶</span>GoStream<span class="orange">.</span></RouterLink>
    <p class="nav-label">个人工作空间</p>
    <nav aria-label="主导航">
      <RouterLink id="nav-library" class="nav-item" exact-active-class="active" to="/"><span>▦</span>视频库<span class="arrow">↗</span></RouterLink>
      <RouterLink id="nav-following" class="nav-item" active-class="active" to="/following"><span>☆</span>关注</RouterLink>
      <RouterLink id="nav-mine" class="nav-item" active-class="active" to="/mine"><span>▷</span>我的视频</RouterLink>
      <RouterLink id="nav-notifications" class="nav-item" active-class="active" to="/notifications" :data-live="notifications.live ? 'yes' : 'no'"><span>✉︎</span>通知<span v-if="notifications.unread" class="nav-count" :aria-label="`${notifications.unread} 条未读通知`">{{ notifications.unread > 99 ? '99+' : notifications.unread }}</span></RouterLink>
      <RouterLink class="nav-item" active-class="active" to="/publish"><span>＋</span>发布视频</RouterLink>
      <RouterLink class="nav-item" active-class="active" to="/account"><span>◎</span>当前用户</RouterLink>
    </nav>
    <div class="sidebar-bottom"><strong>从一个片段开始。</strong><p>收集灵感，分享你的视角。</p><span class="local"><i></i>本地工作台</span></div>
  </aside>
  <div class="shell">
    <header class="topbar">
      <div class="breadcrumb">工作台 <span>/</span><strong>{{ route.meta.title }}</strong></div>
      <div class="account">
        <span id="account-name">{{ session.user?.username || '访客模式' }}</span>
        <RouterLink v-if="session.user" class="button small" to="/account">账户信息</RouterLink>
        <button v-else class="button small" @click="session.requireLogin()">登录 / 注册</button>
        <button v-if="session.user" class="text-button" :disabled="session.publishing" @click="logout">退出</button>
      </div>
    </header>
    <main><RouterView /><footer>GoStream · 让故事流动起来 <span>用户 · 视频 · 你的创作</span></footer></main>
  </div>
  <AuthDialog />
  <div v-if="session.notice" class="toast" role="status">{{ session.notice }}</div>
</template>

import { createApp } from 'vue'
import { createPinia } from 'pinia'
import App from './App.vue'
import { router } from './router'
import { reloadOnMissingScript } from './lib/reload-once'
import './style.css'

reloadOnMissingScript(window, sessionStorage, () => location.reload())

createApp(App).use(createPinia()).use(router).mount('#app')

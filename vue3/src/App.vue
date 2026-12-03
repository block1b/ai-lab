<script setup>
import { RouterLink, RouterView } from 'vue-router'
</script>

<template>
  <div class="page">
    <header class="header">
      <div>
        <h1>Vue 3 学习样例</h1>
        <p class="hint">Pinia 管理状态，Router 4 切换页面，组件使用 &lt;script setup&gt;</p>
      </div>
      <nav class="nav">
        <RouterLink to="/">Todo</RouterLink>
        <RouterLink to="/about">统计</RouterLink>
      </nav>
    </header>

    <RouterView />
  </div>
</template>

<style>
:root {
  color-scheme: light dark;
  --bg: #f6f7f9;
  --panel: #ffffff;
  --text: #1f2328;
  --muted: #636c76;
  --border: #d8dee4;
  --accent: #2563eb;
  --code: #f0f3f6;
}
@media (prefers-color-scheme: dark) {
  :root {
    --bg: #0d1117;
    --panel: #161b22;
    --text: #e6edf3;
    --muted: #9da7b3;
    --border: #30363d;
    --accent: #58a6ff;
    --code: #0d1117;
  }
}
* { box-sizing: border-box; }
body { margin: 0; background: var(--bg); color: var(--text); font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "Microsoft YaHei", sans-serif; line-height: 1.6; }
.page { max-width: 720px; margin: 0 auto; padding: 32px 20px; }
.header { display: flex; justify-content: space-between; align-items: flex-start; gap: 16px; margin-bottom: 24px; flex-wrap: wrap; }
h1 { font-size: 22px; font-weight: 500; margin: 0 0 4px; }
h2 { font-size: 16px; font-weight: 500; margin: 0 0 12px; }
.hint { color: var(--muted); font-size: 13px; margin: 0; }
.nav { display: flex; gap: 12px; padding-top: 6px; }
.nav a { color: var(--accent); text-decoration: none; font-size: 14px; padding-bottom: 3px; border-bottom: 2px solid transparent; }
.nav a.router-link-exact-active { border-bottom-color: var(--accent); }
.card { background: var(--panel); border: 1px solid var(--border); border-radius: 12px; padding: 18px; }
.row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
.filters { margin: 14px 0; }
button { background: var(--accent); color: #fff; border: 0; border-radius: 6px; padding: 5px 10px; cursor: pointer; font-size: 13px; }
input { background: var(--code); color: var(--text); border: 1px solid var(--border); border-radius: 6px; padding: 5px 8px; font-size: 13px; }
ul { margin: 8px 0 0; padding: 0; list-style: none; }
li { padding: 6px 0; border-top: 1px solid var(--border); }
.done { text-decoration: line-through; color: var(--muted); }
.stats { font-size: 14px; }
</style>

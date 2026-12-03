<script setup>
import { storeToRefs } from 'pinia'
import { RouterLink } from 'vue-router'
import { useTodoStore } from '../stores/todo'

const store = useTodoStore()
const { total, doneCount, remaining } = storeToRefs(store)
</script>

<template>
  <div class="card">
    <h2>状态统计</h2>
    <p class="hint">以下数据来自同一个 Pinia store，跨路由共享。</p>
    <ul class="stats">
      <li>任务总数：{{ total }}</li>
      <li>已完成：{{ doneCount }}</li>
      <li>未完成：{{ remaining }}</li>
    </ul>
    <div class="row" style="margin-top: 16px">
      <button @click="store.clearDone()">清除已完成</button>
      <RouterLink to="/">返回 Todo</RouterLink>
    </div>
  </div>
</template>

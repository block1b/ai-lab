<script setup>
import { storeToRefs } from 'pinia'
import { useTodoStore } from '../stores/todo'
import TodoItem from '../components/TodoItem.vue'

const store = useTodoStore()
// state / getters 用 storeToRefs 解构才保持响应性；actions 直接取用
const { text, filter, visible, remaining } = storeToRefs(store)
const { add, toggle, remove } = store
</script>

<template>
  <div class="card">
    <div class="row">
      <input v-model="text" @keyup.enter="add" placeholder="新增任务后回车" />
      <button @click="add">添加</button>
    </div>

    <div class="row filters">
      <button @click="filter = 'all'">全部</button>
      <button @click="filter = 'active'">未完成</button>
      <button @click="filter = 'done'">已完成</button>
      <span>剩余 {{ remaining }}</span>
    </div>

    <ul>
      <TodoItem
        v-for="item in visible"
        :key="item.id"
        :todo="item"
        @toggle="toggle"
        @remove="remove"
      />
    </ul>
  </div>
</template>

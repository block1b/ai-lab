<script setup>
defineProps({
  todo: { type: Object, required: true }
})
const emit = defineEmits(['toggle', 'remove'])
</script>

<template>
  <li class="row">
    <input type="checkbox" :checked="todo.done" @change="emit('toggle', todo.id)" />
    <span :class="{ done: todo.done }">{{ todo.text }}</span>
    <button @click="emit('remove', todo.id)">删除</button>
  </li>
</template>

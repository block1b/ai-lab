import { defineStore } from 'pinia'

export const useTodoStore = defineStore('todo', {
  state: () => ({
    todos: [],
    filter: 'all',
    text: ''
  }),

  getters: {
    visible: (state) => state.todos.filter(t =>
      state.filter === 'all' || (state.filter === 'done' ? t.done : !t.done)
    ),
    remaining: (state) => state.todos.filter(t => !t.done).length,
    total: (state) => state.todos.length,
    doneCount: (state) => state.todos.filter(t => t.done).length
  },

  actions: {
    add() {
      const value = this.text.trim()
      if (!value) return
      this.todos.push({ id: Date.now(), text: value, done: false })
      this.text = ''
    },
    toggle(id) {
      const item = this.todos.find(t => t.id === id)
      if (item) item.done = !item.done
    },
    remove(id) {
      const index = this.todos.findIndex(t => t.id === id)
      if (index > -1) this.todos.splice(index, 1)
    },
    clearDone() {
      this.todos = this.todos.filter(t => !t.done)
    }
  }
})

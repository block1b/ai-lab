import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

export default defineConfig({
  plugins: [vue()],
  server: {
    port: 3000,
    strictPort: true   // 端口被占用时直接报错，不自动递增
  },
  preview: {
    port: 3000,
    strictPort: true
  }
})

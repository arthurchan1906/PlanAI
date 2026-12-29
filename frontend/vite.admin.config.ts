import { resolve } from "path";
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// 管理端（aipmc-server 只读看板）独立构建：仅 admin.html 入口，产物输出到
// frontend/dist-admin，再由发布脚本复制到 aipmc-server/server/adminweb 嵌入。
export default defineConfig({
  root: resolve(__dirname),
  base: "./",
  plugins: [react()],
  build: {
    outDir: resolve(__dirname, "dist-admin"),
    emptyOutDir: true,
    rollupOptions: {
      input: resolve(__dirname, "admin.html"),
    },
    commonjsOptions: {
      transformMixedEsModules: true,
    },
  },
});

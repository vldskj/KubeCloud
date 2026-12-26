import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// The dev server proxies /api (including the console WebSocket) to the API: a local one by default, or
// another with FJORD_DEV_API=http://192.168.160.64:30080 npm run dev
const devAPI = process.env.FJORD_DEV_API ?? "http://localhost:8080";

// The API takes changes only from its own pages, and this server may run on any port.
const headers = { origin: new URL(devAPI).origin };

export default defineConfig({
  plugins: [react()],
  // noVNC 1.7.0 (the screen console) awaits at its top level (core/util/browser.js:152). Only that is let through;
  // the rest of the app keeps Vite's default browser targets.
  esbuild: { supported: { "top-level-await": true } },
  server: { proxy: { "/api": { target: devAPI, ws: true, changeOrigin: true, headers } } },
});

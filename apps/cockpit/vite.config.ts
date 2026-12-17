import adapter from "@sveltejs/adapter-static";
import { sveltekit } from "@sveltejs/kit/vite";
import { vitePreprocess } from "@sveltejs/vite-plugin-svelte";
import { defineConfig } from "vite";

/** The engine API listens on 127.0.0.1:7456. Proxying `/api` and `/health` through the
 *  Vite server (dev and preview) lets the cockpit call the engine same-origin, so one
 *  tailscale-funnel'd origin on 443 can serve the UI and live engine data together. */
const engineProxy = {
  "/api": { target: "http://127.0.0.1:7456", changeOrigin: true },
  "/health": { target: "http://127.0.0.1:7456", changeOrigin: true },
};

/** Vite config — Tauri dev server.
 *
 *  Port 1420 matches `tauri.conf.json` `devUrl`.
 */
export default defineConfig({
  plugins: [
    sveltekit({
      preprocess: vitePreprocess(),
      alias: { $lib: "./src/lib" },
      adapter: adapter({
        pages: "build",
        assets: "build",
        fallback: "index.html",
        precompress: false,
        strict: true,
      }),
      prerender: { entries: [] },
    }),
  ],
  // Keep mutable caches in this worktree, not a shared dependency directory.
  cacheDir: ".svelte-kit/vite-cache",
  server: { port: 1420, strictPort: true, proxy: engineProxy },
  // Allow tailnet-served preview access (tailscale serve -> vite preview); the
  // tailnet is the access boundary, but keep Vite's host check as defense-in-depth.
  // The proxy lets a single funnel'd origin (443) serve both the cockpit UI and the
  // engine API same-origin, which is what makes remote/Chromebook access work.
  preview: { allowedHosts: [".tail2f4708.ts.net"], proxy: engineProxy },
  build: { target: "es2022", sourcemap: true },
  clearScreen: false,
});

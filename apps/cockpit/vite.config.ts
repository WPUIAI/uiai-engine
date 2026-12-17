import adapter from "@sveltejs/adapter-static";
import { sveltekit } from "@sveltejs/kit/vite";
import { vitePreprocess } from "@sveltejs/vite-plugin-svelte";
import { defineConfig } from "vite";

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
  server: { port: 1420, strictPort: true },
  // Allow tailnet-served preview access (tailscale serve -> vite preview); the
  // tailnet is the access boundary, but keep Vite's host check as defense-in-depth.
  preview: { allowedHosts: [".tail2f4708.ts.net"] },
  build: { target: "es2022", sourcemap: true },
  clearScreen: false,
});

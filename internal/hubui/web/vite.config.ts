import tailwindcss from "@tailwindcss/vite";
import { defineConfig } from "vitest/config";

// The bundle lands in ../dist, which internal/hubui embeds (//go:embed
// all:dist). Outside web/ so the Go embed never reaches into node_modules.
export default defineConfig({
  plugins: [tailwindcss()],
  build: {
    outDir: "../dist",
    emptyOutDir: true,
    chunkSizeWarningLimit: 1024,
    rolldownOptions: {
      // Radix and Lucide ship "use client" directives for React Server
      // Components; they are meaningless in this client-only bundle.
      onwarn(warning, warn) {
        if (warning.code === "MODULE_LEVEL_DIRECTIVE") return;
        warn(warning);
      },
    },
  },
  server: {
    // `npm run dev` against a running hub: LOTAN_HUB=http://host:7420 (the
    // legacy SHACHAR_HUB is still read during Expand)
    proxy: {
      "/api": {
        target: process.env.LOTAN_HUB ?? process.env.SHACHAR_HUB ?? "http://127.0.0.1:7420",
        ws: true,
        changeOrigin: true,
      },
    },
  },
  // `npm run preview` serves the built ../dist; the Playwright suite (e2e/)
  // runs against it with the hub API mocked, so there is no proxy here.
  preview: {
    host: "127.0.0.1",
    port: 4173,
    strictPort: true,
  },
  test: {
    environment: "jsdom",
    include: ["test/**/*.test.{ts,tsx}"],
  },
});

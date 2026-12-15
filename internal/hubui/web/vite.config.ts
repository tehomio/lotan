import { defineConfig } from "vitest/config";

// The bundle lands in ../dist, which internal/hubui embeds (//go:embed
// all:dist). Outside web/ so the Go embed never reaches into node_modules.
export default defineConfig({
  build: {
    outDir: "../dist",
    emptyOutDir: true,
    chunkSizeWarningLimit: 1024,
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
  test: {
    environment: "jsdom",
    include: ["test/**/*.test.{ts,tsx}"],
  },
});

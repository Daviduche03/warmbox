import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { fileURLToPath, URL } from "node:url";

// https://vite.dev/config/
export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    // No sourcemaps in the shipped dist (the Go binary embeds it).
    sourcemap: false,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (!id.includes("node_modules")) return undefined;
          if (
            id.includes("/react-dom/") ||
            id.includes("/react/") ||
            id.includes("/scheduler/")
          ) {
            return "vendor-react";
          }
          if (id.includes("/radix-ui/") || id.includes("/@radix-ui/")) {
            return "vendor-radix";
          }
          // recharts is deliberately NOT forced into a manual chunk: it
          // belongs to the lazy dashboard chunk, and forcing it only makes
          // the bundler park shared React code in that chunk and preload it
          // on every page (verified against the build output).
          return undefined;
        },
      },
    },
  },
  resolve: {
    alias: {
      "@": fileURLToPath(new URL("./src", import.meta.url)),
    },
  },
  server: {
    port: 5173,
    proxy: {
      "/api": "http://localhost:7070",
      "/websockify": {
        target: "ws://localhost:7070",
        ws: true,
      },
      "/vnc": "http://localhost:7070",
      "/d": "http://localhost:7070",
      "/p": "http://localhost:7070",
    },
  },
});

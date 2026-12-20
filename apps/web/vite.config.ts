/// <reference types="vitest/config" />
import { defineConfig } from "vite";
import solidPlugin from "@solidjs/vite-plugin";
import tailwindcss from "@tailwindcss/vite";

interface ProxyResponseLike {
  headers: Record<string, string | string[] | undefined>;
}

interface ProxyEventTarget {
  on(event: "proxyRes", listener: (proxyRes: ProxyResponseLike) => void): unknown;
}

function rewriteLocationHeaders(pattern: RegExp, replacement: string) {
  return (proxy: unknown) => {
    (proxy as ProxyEventTarget).on("proxyRes", (proxyRes) => {
      const loc = proxyRes.headers.location;
      if (typeof loc === "string") {
        proxyRes.headers.location = loc.replace(pattern, replacement);
      } else if (Array.isArray(loc)) {
        proxyRes.headers.location = loc.map((v) => v.replace(pattern, replacement));
      }
    });
  };
}

export default defineConfig({
  plugins: [solidPlugin(), tailwindcss()],
  server: {
    port: 5173,
    proxy: {
      "/api": "http://localhost:8080",
      "/ws": {
        target: "ws://localhost:8080",
        ws: true,
      },
      "/whep": {
        target: "http://localhost:8889",
        rewrite: (p) => p.replace(/^\/whep/, ""),
        configure: rewriteLocationHeaders(/^\/(?!whep\/)/, "/whep/"),
      },
      "/hls": {
        target: "http://localhost:8888",
        rewrite: (p) => p.replace(/^\/hls/, ""),
        configure: rewriteLocationHeaders(/^\/(?!hls\/)/, "/hls/"),
      },
    },
  },
  build: {
    target: "es2022",
    outDir: "dist",
  },
  test: {
    environment: "jsdom",
    globals: false,
    clearMocks: true,
    restoreMocks: true,
  },
});

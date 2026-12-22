import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

function sandboxCarrierHeaders() {
  return {
    name: 'sandbox-carrier-headers',
    configureServer(server) {
      server.middlewares.use((request, response, next) => {
        if (request.url?.split('?', 1)[0] === '/sandbox-carrier.html') {
          response.setHeader('Content-Security-Policy', "frame-src 'none'");
          response.setHeader('Cache-Control', 'no-cache');
        }
        next();
      });
    },
    configurePreviewServer(server) {
      server.middlewares.use((request, response, next) => {
        if (request.url?.split('?', 1)[0] === '/sandbox-carrier.html') {
          response.setHeader('Content-Security-Policy', "frame-src 'none'");
          response.setHeader('Cache-Control', 'no-cache');
        }
        next();
      });
    },
  };
}

export default defineConfig(({ mode }) => ({
  plugins: [react(), sandboxCarrierHeaders()],
  server: {
    port: 5173,
    proxy: {
      '/api': {
        target: 'http://127.0.0.1:2100',
        changeOrigin: false
      }
    }
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true
  },
  // Dev-only Origin allowance is handled by the Go daemon (development mode);
  // production builds never widen Host/Origin checks.
  define: {
    __DEV__: mode === 'development'
  }
}));

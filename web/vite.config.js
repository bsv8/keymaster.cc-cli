import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import { sandboxCarrierDocument } from 'keymaster-sandbox';

// 沙箱承载页由所安装的 keymaster-sandbox 生成（构建时写入 dist，dev/preview
// 直接响应），避免静态副本与 Loader 版本漂移。HTTP 头只限制同源嵌入
// （frame-ancestors 'self'），内层导航由页内 CSP meta 约束；不扩大到普通页面。
function sandboxCarrier() {
  const serve = (request, response, next) => {
    if (request.url?.split('?', 1)[0] === '/sandbox-carrier.html') {
      response.setHeader('Content-Security-Policy', "frame-ancestors 'self'");
      response.setHeader('X-Frame-Options', 'SAMEORIGIN');
      response.setHeader('Cache-Control', 'no-cache');
      response.setHeader('Content-Type', 'text/html; charset=utf-8');
      response.end(sandboxCarrierDocument());
      return;
    }
    next();
  };
  return {
    name: 'sandbox-carrier',
    configureServer(server) {
      server.middlewares.use(serve);
    },
    configurePreviewServer(server) {
      server.middlewares.use(serve);
    },
    generateBundle() {
      this.emitFile({ type: 'asset', fileName: 'sandbox-carrier.html', source: sandboxCarrierDocument() });
    },
  };
}

export default defineConfig(({ mode }) => ({
  plugins: [react(), sandboxCarrier()],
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

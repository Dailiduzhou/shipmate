import { createServer } from 'node:http';

const appId = process.env.APP_ID ?? 'node-starter';
const version = {
  app_id: appId,
  source_sha: process.env.SOURCE_SHA ?? '0'.repeat(40),
  build_id: process.env.BUILD_ID ?? 'local',
};
const drainMs = Number(process.env.DRAIN_SECONDS ?? '2.0') * 1000;
let draining = false;

const server = createServer((req, res) => {
  function json(code, data) {
    res.writeHead(code, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify(data));
  }

  const path = req.url.split('?', 1)[0];
  switch (req.method + ' ' + path) {
    case 'GET /':
      return json(200, { service: appId, status: 'ok', message: 'Hello from Shipmate Node Starter' });
    case 'GET /livez':
      return json(200, { status: 'ok' });
    case 'GET /readyz':
      return draining ? json(503, { status: 'draining' }) : json(200, { status: 'ready' });
    case 'GET /version':
      return json(200, version);
    default:
      return json(404, { status: 'not found' });
  }
});

function drain() {
  if (draining) return;
  draining = true;
  setTimeout(() => {
    server.close(() => process.exit(0));
    server.closeIdleConnections?.();
  }, drainMs);
}

process.on('SIGTERM', drain);
process.on('SIGINT', drain);
server.listen(Number(process.env.PORT || 8080), '0.0.0.0');

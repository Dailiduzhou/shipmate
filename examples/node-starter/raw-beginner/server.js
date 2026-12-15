import { createServer } from 'node:http';

const server = createServer((req, res) => {
  if (req.method === 'GET' && req.url.split('?', 1)[0] === '/') {
    res.writeHead(200, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('Hello from Node.js');
    return;
  }

  res.writeHead(404);
  res.end();
});

server.listen(Number(process.env.PORT || 8080), '0.0.0.0');

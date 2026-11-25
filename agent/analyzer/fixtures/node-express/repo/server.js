const express = require('express');
const app = express();

app.get('/livez', (_req, res) => res.status(200).send('ok'));
app.get('/readyz', async (_req, res) => {
  const ok = await probeDatabase();
  res.status(ok ? 200 : 503).end();
});
app.get('/version', (_req, res) =>
  res.json({
    app_id: process.env.APP_ID,
    source_sha: process.env.SOURCE_SHA,
    build_id: process.env.BUILD_ID,
  }),
);

const port = process.env.PORT || 8080;
const server = app.listen(port, () => console.log(`listening on ${port}`));

process.on('SIGTERM', () => {
  server.close(() => process.exit(0));
});

async function probeDatabase() {
  return Boolean(process.env.POSTGRES_DSN);
}

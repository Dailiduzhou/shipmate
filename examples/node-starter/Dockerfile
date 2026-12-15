ARG NODE_IMAGE=node:22-alpine@sha256:2dcba0c1231f6aeb65339ab6c76a46f4c1e5f697de5a48243abdcbf50edbc498
FROM ${NODE_IMAGE} AS check
WORKDIR /app
COPY package.json server.js ./
ARG NPM_TARBALL_DIR=""
RUN --mount=type=bind,target=/workspace,ro \
    if [ -n "${NPM_TARBALL_DIR}" ] && [ -d "${NPM_TARBALL_DIR}" ]; then \
      npm install --offline --no-audit --no-fund --omit=dev "${NPM_TARBALL_DIR}"/*.tgz; \
    fi && node --check server.js

FROM ${NODE_IMAGE}
ARG APP_ID=node-starter
ARG SOURCE_SHA=0000000000000000000000000000000000000000
ARG BUILD_ID=local
ENV APP_ID=${APP_ID} SOURCE_SHA=${SOURCE_SHA} BUILD_ID=${BUILD_ID} NODE_ENV=production
WORKDIR /app
COPY --from=check /app /app
USER 10001:10001
EXPOSE 8080
CMD ["node", "/app/server.js"]

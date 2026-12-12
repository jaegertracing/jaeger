# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

FROM node:22.23.5-alpine@sha256:4e5e4d771c83a7427bf92fa7706b43a3bb0e0374ff2583319a4af2e46e05e694

WORKDIR /app

COPY package.json package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts

COPY api-v3-fixtures.json validate-api-v3-fixtures.js ./

ENTRYPOINT ["node", "/app/validate-api-v3-fixtures.js"]
CMD ["/repo"]

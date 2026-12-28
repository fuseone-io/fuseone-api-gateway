# Built on Debian 12 for the glibc the runtime image has: the standalone
# output carries native modules (sharp).
FROM node:22-bookworm-slim AS base

# Install pnpm
RUN corepack enable && corepack prepare pnpm@12.30.1 --activate

# ---------- Dependencies ----------
FROM base AS deps
WORKDIR /app

COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile

# ---------- Build ----------
FROM base AS builder
WORKDIR /app

COPY --from=deps /app/node_modules ./node_modules
COPY . .

# Build-time env vars
ARG NEXT_PUBLIC_API_URL=http://localhost:8080
ENV NEXT_PUBLIC_API_URL=${NEXT_PUBLIC_API_URL}

RUN pnpm build

# ---------- Runtime ----------
# Distroless Node.js 22: no shell, no package manager; runs as uid 65532.
# The entrypoint is node. For debugging use the :debug-nonroot variant or an
# ephemeral container (kubectl debug).
FROM gcr.io/distroless/nodejs22-debian12:nonroot@sha256:13593b7570658e8477de39e2f4a1dd25db2f836d68a0ba771251572d23bb4f8e AS runner
WORKDIR /app

ENV NODE_ENV=production
ENV NEXT_TELEMETRY_DISABLED=1

COPY --from=builder /app/public ./public

# Next.js standalone output; it writes its cache under .next
COPY --from=builder --chown=65532:65532 /app/.next/standalone ./
COPY --from=builder --chown=65532:65532 /app/.next/static ./.next/static

EXPOSE 3000
ENV PORT=3000
ENV HOSTNAME="0.0.0.0"

CMD ["server.js"]

FROM golang:1.24-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /gateway-api ./cmd/gateway-api
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /control-plane ./cmd/control-plane

# docker build --target control-plane: streams the gateway config to the
# fuseone-gw data planes. Mount the PKI directory at /pki.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS control-plane
COPY --from=builder /control-plane /control-plane
# What this build supports, by exact token: each stream gets only the
# consumers its data plane enforces. The demo's installer checks it.
LABEL io.fuseone.cp.capabilities="consumer-service-binding-filter"
ENV CONTROL_PLANE_PKI_DIR=/pki
EXPOSE 9443
ENTRYPOINT ["/control-plane"]
CMD ["serve"]

# gateway-api, the default target. Distroless: CA certificates and time
# zones, no shell, no package manager; runs as uid 65532. Backups clone into
# /tmp. For debugging use the :debug-nonroot variant or an ephemeral
# container (kubectl debug).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=builder /gateway-api /gateway-api

EXPOSE 8080

CMD ["/gateway-api"]

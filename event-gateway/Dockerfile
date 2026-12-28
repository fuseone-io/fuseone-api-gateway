FROM golang:1.24-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /event-gateway ./cmd/event-gateway

# Distroless: CA certificates and time zones, no shell, no package manager;
# runs as uid 65532. The container healthcheck is `event-gateway
# healthcheck`. For debugging use the :debug-nonroot variant or an ephemeral
# container (kubectl debug).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=builder /event-gateway /usr/local/bin/event-gateway

EXPOSE 8090

ENTRYPOINT ["/usr/local/bin/event-gateway"]

FROM golang:1.24-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /gateway-api ./cmd/gateway-api
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /control-plane ./cmd/control-plane

# docker build --target control-plane: streams the gateway config to the
# fuseone-gw data planes. Mount the PKI directory at /pki.
FROM gcr.io/distroless/static-debian12:nonroot AS control-plane
COPY --from=builder /control-plane /control-plane
COPY LICENSE NOTICE /licenses/
ENV CONTROL_PLANE_PKI_DIR=/pki
EXPOSE 9443
ENTRYPOINT ["/control-plane"]
CMD ["serve"]

FROM alpine:3.20

RUN apk --no-cache add ca-certificates

COPY --from=builder /gateway-api /gateway-api
COPY LICENSE NOTICE /licenses/

EXPOSE 8080

CMD ["/gateway-api"]

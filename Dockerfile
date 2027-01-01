FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /app

COPY go.mod ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=0.1.0" -o my-vinyl-api .

# ---- runtime ----
FROM ghcr.io/cujarrett/base-distroless:static-debian13@sha256:30d2c3d27cd6aaa220d8716e8be5771bb3bab6222ef9f0882c3984daabf9a2ab

WORKDIR /app

COPY --from=builder /app/my-vinyl-api .

EXPOSE 8080

ENTRYPOINT ["./my-vinyl-api"]

FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /app

COPY go.mod ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=0.1.0" -o my-vinyl-api .

# ---- runtime ----
FROM ghcr.io/cujarrett/base-distroless:static-debian13@sha256:819f63737603be72e5d5304abd7b4c4103abc175708016e81f4f0b4fd6b92696

WORKDIR /app

COPY --from=builder /app/my-vinyl-api .

EXPOSE 8080

ENTRYPOINT ["./my-vinyl-api"]

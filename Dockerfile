# syntax=docker/dockerfile:1.6
#
# Multi-stage build: компилируем статически слинкованный бинарник на Go 1.25
# (соответствует директиве `go 1.25.0` в go.mod), затем кладём его в минимальный
# distroless-образ.

FROM golang:1.25-alpine AS builder

WORKDIR /src

# Сначала только модули — для кэширования слоя зависимостей.
COPY go.mod go.sum* ./
RUN go mod download

# Затем исходники.
COPY . .

# Статическая сборка (без cgo), линкуем символы и убираем дебаг-инфу.
ENV CGO_ENABLED=0 GOOS=linux GOARCH=amd64
RUN go build -trimpath -ldflags="-s -w" -o /out/parser ./cmd/parser


FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app

COPY --from=builder /out/parser /app/parser
COPY config.yaml /app/config.yaml
COPY migrations /app/migrations

USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/app/parser", "-config", "/app/config.yaml"]

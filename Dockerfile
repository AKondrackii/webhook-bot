FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/webhook-bot ./cmd/webhook-bot

FROM alpine:3.23
RUN apk add --no-cache ca-certificates && addgroup -S -g 10001 bot && adduser -S -D -H -u 10001 -G bot bot
COPY --from=build /out/webhook-bot /usr/local/bin/webhook-bot
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/webhook-bot"]
CMD ["-config", "/etc/webhook-bot/config.yaml"]

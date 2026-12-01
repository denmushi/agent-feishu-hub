FROM golang:1.25 AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/agent-feishu-hub ./cmd/agent-feishu-hub

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /out/agent-feishu-hub /usr/local/bin/agent-feishu-hub
WORKDIR /var/lib/agent-feishu-hub
EXPOSE 8790
ENTRYPOINT ["/usr/local/bin/agent-feishu-hub"]
CMD ["hub", "-c", "/config/hub.yaml"]

FROM golang:1.27-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/flowweaver ./cmd/flowweaver

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata && adduser -D -H flowweaver
WORKDIR /app
COPY --from=builder /out/flowweaver /usr/local/bin/flowweaver
RUN mkdir -p /data && chown flowweaver:flowweaver /data

USER flowweaver
EXPOSE 8090
VOLUME ["/data"]

ENTRYPOINT ["flowweaver"]
CMD ["serve", "--addr", "0.0.0.0:8090", "--db", "/data/flowweaver.db"]

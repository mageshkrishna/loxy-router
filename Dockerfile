FROM golang:1.26-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w -X main.version=${VERSION}" -o loxy-router .

FROM scratch
COPY --from=builder /app/loxy-router /loxy-router
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
# 8080 HTTP proxy + metrics; 9002 endpoint picker (gRPC); 9003 picker health
EXPOSE 8080 9002 9003
ENTRYPOINT ["/loxy-router"]

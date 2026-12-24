# syntax=docker/dockerfile:1

FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/tsopen-server ./cmd/tsopen-server && \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/tsopen-client ./cmd/tsopen-client

FROM alpine:3.20
RUN adduser -D -H -u 10001 tsopen && \
    mkdir -p /data && chown tsopen:tsopen /data
COPY --from=build /out/tsopen-server /out/tsopen-client /usr/local/bin/
COPY config.example.toml /etc/tsopen/config.toml
# Persist state in the volume instead of memory-only.
RUN sed -i 's|^# state_file = "tsopen-state.json"|state_file = "/data/tsopen-state.json"|' /etc/tsopen/config.toml
USER tsopen
WORKDIR /data
EXPOSE 9987/tcp 9988/udp
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:9987/healthz || exit 1
ENTRYPOINT ["tsopen-server"]
CMD ["-config", "/etc/tsopen/config.toml"]

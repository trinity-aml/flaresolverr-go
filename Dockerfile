# docker build -t flaresolverr-go .
FROM docker.io/library/golang:1.26-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Without it the binary has the version of internal/buildinfo/version.go.
ARG VERSION=
RUN CGO_ENABLED=0 go build -trimpath -o /out/flaresolverr \
    -ldflags "-s -w ${VERSION:+-X github.com/trinity-aml/flaresolverr-go/internal/buildinfo.Version=$VERSION}" \
    ./cmd/flaresolverr

FROM docker.io/library/debian:trixie-slim
LABEL org.opencontainers.image.source="https://github.com/trinity-aml/flaresolverr-go" \
      org.opencontainers.image.description="FlareSolverr-compatible proxy that drives a real browser" \
      org.opencontainers.image.licenses="GPL-3.0-only"
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates chromium chromium-driver curl fonts-liberation tini xvfb \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --uid 1000 flaresolverr \
    && install -d -o flaresolverr -g flaresolverr /config
COPY LICENSE NOTICE /usr/share/doc/flaresolverr/
COPY --from=build /out/flaresolverr /usr/local/bin/flaresolverr

# The driver belongs to the browser of the image. Profiles would go to /dev/shm
# otherwise, which has only 64 MB in a container.
ENV PORT=8191 \
    DRIVER_PATH=/usr/bin/chromedriver \
    DRIVER_AUTO_DOWNLOAD=false \
    FLARESOLVERR_TMPDIR=/tmp
USER flaresolverr
# init.yaml is read from here, and the settings page writes it here.
WORKDIR /config
EXPOSE 8191
HEALTHCHECK --interval=15s --timeout=5s --start-period=15s --retries=3 \
    CMD curl -fsS -o /dev/null "http://127.0.0.1:${PORT}/health"
# Chrome leaves processes behind that only an init collects.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/flaresolverr"]

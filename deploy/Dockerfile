# syntax=docker/dockerfile:1
# Build from source:           docker build -f deploy/Dockerfile .
# Use a program built before:  docker build -f deploy/Dockerfile --target prebuilt .

FROM --platform=$BUILDPLATFORM node:24-alpine AS ui
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
COPY --from=ui /src/web/dist ./web/dist
ARG VERSION=dev TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/derby2 ./cmd/derby2

# No shell, no package manager, and a user without rights.
FROM gcr.io/distroless/static-debian13:nonroot AS base
COPY --chown=65532:65532 --chmod=700 deploy/empty /data
COPY --chown=65532:65532 --chmod=700 deploy/empty /keys
VOLUME ["/data", "/keys"]
EXPOSE 8420 8421
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s CMD ["/derby2", "health"]
ENTRYPOINT ["/derby2"]

FROM base AS prebuilt
COPY bin/linux/derby2 /derby2

FROM base
COPY --from=build /out/derby2 /derby2

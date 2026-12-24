# Builds everything from source, on any Docker: docker build -f deploy/Dockerfile .
FROM node:24-alpine@sha256:deb5d6677935319519001805859a80efb24b45a7e9e291f574809f3b938eba6f AS ui
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web ./
RUN npm run build

FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
COPY --from=ui /src/web/dist ./web/dist
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/derby2 ./cmd/derby2

# No shell, no package manager, and a user without rights. Keep in step with Dockerfile.prebuilt.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --chown=65532:65532 deploy/empty /data
COPY --chown=65532:65532 deploy/empty /keys
COPY --from=build /out/derby2 /derby2
VOLUME ["/data", "/keys"]
EXPOSE 8420 8421
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s CMD ["/derby2", "health"]
ENTRYPOINT ["/derby2"]

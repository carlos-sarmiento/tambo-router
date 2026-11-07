# syntax=docker/dockerfile:1
# The build stage runs on the builder's own platform and cross-compiles for the
# target, so arm64 images (arm64 hosts) need no emulation.
FROM --platform=$BUILDPLATFORM golang:1.25-bookworm AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/tambo ./cmd/tambo

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/tambo /tambo
# The Docker socket is commonly root-owned; mounting it already grants root-equivalent host access.
USER 0:0
EXPOSE 8080
ENTRYPOINT ["/tambo"]

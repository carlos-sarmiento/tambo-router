# syntax=docker/dockerfile:1
FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/tambo ./cmd/tambo

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/tambo /tambo
# The Docker socket is commonly root-owned; mounting it already grants root-equivalent host access.
USER 0:0
EXPOSE 8080
ENTRYPOINT ["/tambo"]

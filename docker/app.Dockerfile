# One image per binary: build with --build-arg CMD=api|worker|migrate.
FROM golang:1.27.4-bookworm AS build
ARG CMD
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN test -n "$CMD" \
 && CGO_ENABLED=0 go build -trimpath -o /out/app ./cmd/${CMD} \
 && CGO_ENABLED=0 go build -trimpath -o /out/healthcheck ./cmd/healthcheck \
 && mkdir -p /out/data/blobs

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
COPY --from=build /out/healthcheck /healthcheck
COPY --from=build --chown=nonroot:nonroot /out/data /data
# Routing config (TT_ROUTING_FILE is relative to the working directory, /).
COPY --from=build /src/config /config
WORKDIR /
USER nonroot
ENTRYPOINT ["/app"]

FROM --platform=$BUILDPLATFORM golang:1.26.12-bookworm AS build
WORKDIR /src
COPY api-go/go.mod api-go/go.sum ./
RUN go mod download && go mod verify
COPY api-go/*.go ./
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -tags nodynamic -trimpath -ldflags="-s -w" -o /out/maya-api .

FROM scratch
ARG GIT_COMMIT=development
ENV GIT_COMMIT=$GIT_COMMIT DATABASE_DIR=/database GOMEMLIMIT=192MiB HOST=0.0.0.0 PORT=8080
LABEL org.opencontainers.image.source="https://github.com/42task/maya-server-go" \
      org.opencontainers.image.revision=$GIT_COMMIT
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/maya-api /maya-api
COPY api/database/*.sql api/database/gb-default.webp api/database/gb-gallery.json.gz /database/
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 CMD ["/maya-api", "-healthcheck"]
ENTRYPOINT ["/maya-api"]
CMD ["-migrate-and-serve"]

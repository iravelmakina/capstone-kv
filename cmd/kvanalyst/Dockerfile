# The data analyst's image (Bonus 2, ADR-0044, ADR-0048). Built from the repository root:
#   docker build -f cmd/kvanalyst/Dockerfile -t kvanalyst:local .
# It holds kvanalyst and kvmcp, which kvanalyst starts in read-only mode. It runs with only
# what a question needs (make ask): the Gemini key, the read-only analyst key, and its
# run-record directory. No AWS credentials, no other API key, no shell.
FROM --platform=$BUILDPLATFORM golang:1.25-bookworm AS build
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY cmd/kvmcp ./cmd/kvmcp
COPY cmd/kvanalyst ./cmd/kvanalyst
RUN cd cmd/kvmcp && go mod download && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/kvmcp .
RUN cd cmd/kvanalyst && go mod download && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/kvanalyst .

# distroless: no shell, CA certificates for the model API, a non-root user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kvmcp /kvmcp
COPY --from=build /out/kvanalyst /kvanalyst
COPY cmd/kvanalyst/testdata /testdata
WORKDIR /work
USER nonroot:nonroot
ENTRYPOINT ["/kvanalyst"]

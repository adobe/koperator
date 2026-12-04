FROM golang:1.27@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS builder

WORKDIR /workspace

# Build from the repository root to use the root Go module.
COPY go.mod go.sum ./
COPY hack/kafka-test-pod/main.go ./
RUN CGO_ENABLED=0 go build -o app main.go

FROM scratch
COPY --from=builder /workspace/app .
ENTRYPOINT ["/app"]

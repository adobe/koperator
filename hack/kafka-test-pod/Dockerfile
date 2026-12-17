FROM golang:1.27@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS builder

WORKDIR /workspace

# Build from the repository root to use the root Go module.
COPY go.mod go.sum ./
COPY hack/kafka-test-pod/main.go ./
RUN CGO_ENABLED=0 go build -o app main.go

FROM scratch
COPY --from=builder /workspace/app .
ENTRYPOINT ["/app"]

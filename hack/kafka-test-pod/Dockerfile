FROM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS builder

WORKDIR /workspace

# Build from the repository root to use the root Go module.
COPY go.mod go.sum ./
COPY hack/kafka-test-pod/main.go ./
RUN CGO_ENABLED=0 go build -o app main.go

FROM scratch
COPY --from=builder /workspace/app .
ENTRYPOINT ["/app"]

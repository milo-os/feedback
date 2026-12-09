# A fake GitHub for end-to-end tests. Build from the repository root:
#
#   docker build -f test/fakegithub/Dockerfile -t fake-github .

# Build stage
FROM golang:1.27-alpine AS builder

WORKDIR /workspace

COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY test/fakegithub/ test/fakegithub/

RUN CGO_ENABLED=0 GOOS=linux go build -o fake-github ./test/fakegithub/cmd/fake-github

# Runtime stage
FROM gcr.io/distroless/static:nonroot

WORKDIR /
COPY --from=builder /workspace/fake-github .
USER 65532:65532
EXPOSE 8080

ENTRYPOINT ["/fake-github"]

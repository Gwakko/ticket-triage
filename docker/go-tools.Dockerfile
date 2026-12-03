# Toolbox for tests, generation and linting. The repository is bind-mounted at /src.
FROM golang:1.27.4-bookworm
ARG GOLANGCI_LINT_VERSION=v2.15.0
ENV GOFLAGS=-buildvcs=false
RUN GOBIN=/usr/local/bin go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION} \
 && rm -rf /go/pkg/mod /root/.cache/go-build
WORKDIR /src
CMD ["sleep", "infinity"]

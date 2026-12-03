# Toolbox for tests, generation and linting. The repository is bind-mounted at /src.
FROM golang:1.27.4-bookworm
ENV GOFLAGS=-buildvcs=false
WORKDIR /src
CMD ["sleep", "infinity"]

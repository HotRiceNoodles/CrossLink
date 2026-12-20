FROM golang:1.26-alpine AS builder
RUN apk add --no-cache git
# VERSION / COMMIT / DATE are passed by CI or scripts/install.sh via
# --build-arg. They are build args and NOT read here from `git`/`date` on
# purpose: .dockerignore excludes .git (so git always failed and Commit was
# empty), and `date` bakes the wall clock into the binary, which made every
# build of identical source produce a different image — an "upgrade" that
# changed nothing would still look like a new version and restart the
# gateway. With caller-supplied values, the same source yields the same
# binary. DATE should be the commit time (stable), not "now".
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-s -w \
	-X github.com/crosslink/internal/version.Version=${VERSION} \
	-X github.com/crosslink/internal/version.Commit=${COMMIT} \
	-X github.com/crosslink/internal/version.Date=${DATE}" \
	-o /crosslink ./cmd/server

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
RUN adduser -D -H crosslink
# Pre-create the writable data dir with the right owner: compose mounts a
# named volume here (settle journal lives in data/settle-journal). A fresh
# named volume inherits the image dir's ownership, so the non-root process
# can create files on first boot.
RUN mkdir -p /app/data && chown crosslink:crosslink /app/data
COPY --from=builder /crosslink /usr/local/bin/crosslink
COPY deployments/docker/config.yaml /app/configs/config.yaml
COPY configs/providers.example.yaml /app/configs/providers.yaml
COPY migrations/ /app/migrations/
WORKDIR /app
USER crosslink
EXPOSE 8080
ENTRYPOINT ["crosslink"]

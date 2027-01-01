# Copyright (c) 2026-2027 Will Garner, under the name True Mirror Games
# Licensed under the GNU AGPL, version 3, with additional terms:
# see the server's LICENSE and ADDITIONAL-TERMS.md.

# The obpl server's image, for Cloud Run. Build it from an export of one
# commit, never from a checkout: everything in the build context is
# published.
#
#   git archive --format=tar COMMIT -- . ':(exclude)private' |
#     docker build -f server/obpl-server/Dockerfile -
#
# The server is pure Go (no cgo), so it is one static binary on a
# distroless base: CA certificates for Cloud Storage, no shell, a non-root
# user. Run it with --bucket B --firestore P; Cloud Run sets PORT.
#
# The image also holds the build context, the commit's tracked files, as
# /site: the server serves its docs as web pages, and logs one line saying
# what it serves, "site /site: N docs". .dockerignore leaves out .git, the
# private folder and the Starter Bots' built files from any context, and
# the server refuses to start on a tree that holds a folder named private.
FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY server ./server
COPY internal ./internal
COPY sdk ./sdk
COPY engine ./engine
RUN CGO_ENABLED=0 go build -trimpath -ldflags=-s -o /obpl-server ./server/obpl-server

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /obpl-server /obpl-server
COPY . /site
ENTRYPOINT ["/obpl-server", "--site", "/site"]

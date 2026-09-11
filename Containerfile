# Two stages: build a fully static binary, then ship it on nothing at all.
#
# The result is roughly 15 MB containing exactly one executable and one
# certificate bundle. No shell, no package manager, and no CVE surface outside
# the Go binary itself — which is the property that matters for a service
# expected to still be running in ten years with nobody maintaining it.

FROM docker.io/library/golang:1.26-trixie AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# A go build inside a checkout stamps the version and commit into the binary by
# itself. This one cannot: .containerignore keeps .git out of the context, and
# letting it in would not help, because the files kept out alongside it would
# make every build look modified. So the Makefile passes both in.
ARG VERSION=dev
ARG COMMIT=

# CGO_ENABLED=0 is what makes the scratch stage below possible, and that is only
# possible because modernc.org/sqlite is a pure-Go SQLite. Swapping in
# mattn/go-sqlite3 would silently break this file.
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
        -trimpath \
        -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
        -o /out/surl ./cmd/surl

# Fail the build rather than the deploy if the binary is not actually static.
RUN if ldd /out/surl 2>/dev/null | grep -q "=>"; then \
        echo "binary is dynamically linked; the scratch stage would not run" >&2; \
        exit 1; \
    fi

# Prove the binary works before shipping it.
RUN /out/surl version

# An empty directory owned by the unprivileged runtime user. Container runtimes
# seed a new named volume from the image's directory, ownership included, which
# is what lets the container write to /data as uid 65532. Without it a fresh
# volume belongs to root and the container cannot use it.
RUN mkdir -p /data-skeleton


FROM scratch

# LDAPS needs a trust store. If the directory's certificate authority is not a
# public one (an institutional or research-network CA that every workstation
# on site trusts is still unknown here), either mount the host's own bundle
# read-only over this path, or mount the CA's PEM elsewhere and point
# SURL_LDAP_CA_FILE at it; the application appends that one to this pool.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

COPY --from=build /out/surl /surl

COPY --from=build --chown=65532:65532 /data-skeleton /data

# Timezone data is compiled into the binary (see the time/tzdata import in
# main.go), so the image needs no /usr/share/zoneinfo.

# An unprivileged port by default, so the container needs no added capability
# and no sysctl to bind it, whatever runtime starts it. Override with
# SURL_LISTEN if something in front of it expects otherwise.
EXPOSE 8080
VOLUME ["/data"]

ENTRYPOINT ["/surl"]
CMD ["serve"]

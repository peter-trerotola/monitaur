# montitaur ships as a static binary on `scratch`: no shell, no package
# manager, no libc, nothing for an attacker to pivot into. The only thing it
# needs from a distro is the CA bundle, so one alpine stage supplies that and
# is thrown away.
#
# goreleaser builds the binary and places it in the build context; `docker
# build .` on its own expects a `montitaur` binary beside this file (see the
# `docker-build` Makefile target).
FROM alpine:3.21 AS certs
RUN apk add --no-cache ca-certificates

FROM scratch

COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY montitaur /montitaur

# Non-root by uid, because scratch has no /etc/passwd to name a user in.
USER 65532:65532

ENTRYPOINT ["/montitaur"]

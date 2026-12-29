# Pinned by digest; Dependabot updates tag and digest together.
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# Deliberately NOT version-pinned: the tor package and `apk upgrade`. Alpine
# keeps only the current version of each package in its repository, so a
# pinned version would break the build as soon as a fix is released. New
# versions arrive on each build from scratch: the daily CI retest of dev
# (which also runs Trivy on the result) and the Monday --no-cache rebuild
# in deploy/update.sh.
RUN apk upgrade --no-cache && apk add --no-cache tor \
 && mkdir -p /var/lib/tor/forum /run/forum \
 && chown -R tor:tor /var/lib/tor && chmod 700 /var/lib/tor /var/lib/tor/forum \
 && chown 65532:65532 /run/forum
LABEL org.opencontainers.image.source=https://github.com/ArcoverdePedro/dwforum
COPY torrc /etc/tor/torrc
COPY --chmod=755 start.sh /start.sh
USER tor
HEALTHCHECK --interval=60s --timeout=10s --start-period=120s CMD test -s /var/lib/tor/forum/hostname
ENTRYPOINT ["/start.sh"]

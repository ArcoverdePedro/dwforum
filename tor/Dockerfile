FROM alpine:3.25
# tor comes from Alpine's repo: the scheduled CI rebuild picks up security fixes.
RUN apk upgrade --no-cache && apk add --no-cache tor \
 && mkdir -p /var/lib/tor/forum /run/forum \
 && chown -R tor:tor /var/lib/tor && chmod 700 /var/lib/tor /var/lib/tor/forum \
 && chown 65532:65532 /run/forum
COPY torrc /etc/tor/torrc
COPY --chmod=755 start.sh /start.sh
USER tor
HEALTHCHECK --interval=60s --timeout=10s --start-period=120s CMD test -s /var/lib/tor/forum/hostname
ENTRYPOINT ["/start.sh"]

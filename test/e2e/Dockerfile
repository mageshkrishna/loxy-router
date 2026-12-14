# Wraps a locally built binary: faster than the full multi-stage build.
FROM scratch
COPY loxy-router /loxy-router
ENTRYPOINT ["/loxy-router"]

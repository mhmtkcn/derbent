# Derbent — BGP Doctor v0.4.0

Named for the historic guarded passages of the Ottoman era.

Independent Internet routing diagnostics by Mehmet Akcin, founder and CEO of EdgeUno. No preferential treatment of any ASN. Public domain: https://bgp.akcin.net.

> **Before production use.** Use this software at your own risk. We
> recommend testing each release in a staging environment that mirrors
> production. In particular, verify routing results against independent
> sources.

## Run

Requires Go 1.27.5+.

    go test ./...
    sh build.sh ./derbent
    ./derbent

Open http://127.0.0.1:8080. Alternatively build with Docker and bind port 8080 to loopback behind an HTTPS reverse proxy.

    docker build --build-arg BUILD_REVISION=$(git rev-parse --short=12 HEAD) -t derbent .
    docker run --rm -p 127.0.0.1:8080:8080 derbent

## API

- GET /api/v1/diagnose?resource=AS7195
- GET /api/v1/diagnose?resource=1.1.1.1
- GET /api/v1/diagnose?resource=1.1.1.0%2F24
- GET /api/v1/rpki?asn=AS13335&prefix=1.1.1.0%2F24
- GET /api/v1/paths?resource=1.1.1.0%2F24 (bounded on-demand BGP state; minimum /16 IPv4 or /32 IPv6)
- GET /api/v1/version (release version, UTC build timestamp and revision)
- GET /api/v1/diagnose-stream?resource=AS7195 (NDJSON: start, dataset updates, done)
- GET /healthz

ASN reports show the holder, RIS prefix counts and neighbors, recent observed prefix lists, and IRR consistency. Prefix/IP reports show observed routing status, exact origin pairs (up to 8) and per-pair RPKI validation. ASN-wide RPKI coverage is not implemented; use the separate origin-pair endpoint. Source errors and retrieval timestamps are exposed individually. Partial reports are intentional. Raw evidence retains its original source language and field names. Core UI is available in English, Spanish, Portuguese and Turkish.

## Deployment and public presentation

Use `sh build.sh ./derbent` for a stamped native build, then install the binary and restart the existing service. An ordinary `go build` is supported but shows the build date as not stamped; it never substitutes the current date. Day/night/system appearance is stored locally. The feedback form opens a prefilled email draft to mehmet@akcin.net; no message is sent or stored by the application. Public pages omit repository links and raw JSON panels, while preserving data attribution, retrieval times and error status. The JSON API remains available.

## Explorer

Tabbed overview, prefixes, connectivity, routing security and evidence. Prefix and ASN drill-down, paginated filters, individual RPKI checks, related prefixes, and on-demand observed AS paths. Path direction describes observed AS_PATH order, not contracts. Paths are grouped by observed prefix and AS sequence, sorted by observation count, and displayed up to 30 groups. Recent searches are stored only in the browser and can be cleared. No ASN-wide RPKI coverage is inferred.

## Methodology and limitations

Source: RIPE NCC RIPEstat / RIS (https://stat.ripe.net/docs/data-api/ripestat-data-api). The default routing snapshots are not real time; they may exclude low-visibility routes. Recent announced prefixes may no longer be active. Neighbor observations do not establish commercial relationships. RPKI validates origin authorization only; no leak or hijack verdict is inferred. No invented network health score. An unavailable source is not treated as zero or as a pass. Data retrieval timestamps are not observation timestamps; inspect source evidence for the latter.

## Security and deployment

Fixed upstream hostname, no user-supplied outbound URLs, no redirects, strict resource parsing, bounded response size, concurrency limits, shared upstream request budget, timeouts, bounded cache, nonroot container. No router credentials or private routing data. Before exposing publicly: configure TLS, per-client edge rate limits, monitoring, review provider terms, and register the sourceapp identifier with RIPE NCC as appropriate. Commercial use requires contacting RIPE NCC. This is a noncommercial prototype. Test live upstream schema, failure modes, browser behavior and deployment before publishing. No source code or deployment settings from other projects are required.

License: BSD-3-Clause (see LICENSE). Data remains subject to provider terms.

## Performance

The embedded homepage is gzip-compressed once per process and revalidated with ETags. Routing results remain no-store at the HTTP layer. Upstream queries share in-flight work, have a bounded shared timeout and preserve the existing global rate budget; successful source payloads use a five-minute cache limited to 32 MiB of estimated retained content and 256 entries. The browser renders incoming summaries progressively and builds expensive prefix/neighbor views on demand. Streaming requires buffering to be disabled on the reverse proxy. The legacy JSON endpoint remains available. Run `go test -race ./...` and `go test -bench=. -benchmem` for local performance checks. Cold requests still depend on RIPEstat; no production latency claims are made. Upstream answers may be up to 8 MiB uncompressed, and Derbent waits up to 25 seconds for RIPEstat to start answering (30 seconds per request), because cold queries for very large networks are slow; RIPEstat caches them, so a retry is usually fast. A source that does not answer in time is reported as such rather than as a negative finding.

## Project information

Project overview: [Derbent](https://mehmet.akcin.net/tools/derbent/), an open-source project by [Mehmet Akcin](https://mehmet.akcin.net/).

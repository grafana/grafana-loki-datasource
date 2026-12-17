# Changelog

## Unreleased

- Add a `validateQuery` resource that reports how much data a query reads, for callers such as the Query Gateway. It resolves the query window the way the plugin does, including `$__auto`, `[range]`, `offset`, scopes, and `startNs`/`endNs`, and returns the index stats for it, with the span it reads as `windowStart` and `windowEnd`.
- Fix query stats missing for metric queries that return no data. The backend now keeps them on a field-less frame, and the frontend drops that frame so query splitting still sees an empty result.

## 13.2.6

- Keep the autocomplete popup on screen in Code mode
- Full-Text Index: send each time split the range of its query, and Loki's size estimate for the query once Loki returns it, so Loki can gate and look up filter literals in the Full-Text Index index once for the whole query.
- Adds datasource configuration schema
- Fix SQL expressions, alert rules, and API calls getting only 100 log lines when the query has no line limit. They now use the data source's Maximum lines setting, default 1,000, as panels do.
- Fix: Restore POST queries through the Grafana data source proxy for instant queries, range queries, labels, label values, and series, with or without `/loki` in the data source URL. These routes require `datasources:query` permission; non-allowlisted writes remain blocked.
- Fix a connection freeze between Grafana and the plugin under heavy query load by updating google.golang.org/grpc to v1.85.0 ([grpc/grpc-go#9330](https://github.com/grpc/grpc-go/issues/9330))

## 13.2.5

- Fix security vulnerabilities (CVE-2026-78669, CVE-2026-78660, CVE-2026-78659) in `golang.org/x/net`

## 13.2.4

- Logline: read and expose stats when available ([#210](https://github.com/grafana/grafana-loki-datasource/pull/210))
- Chore: Update node.js to v24.22.1 ([#194](https://github.com/grafana/grafana-loki-datasource/pull/194))
- Chore: Dependency bump ([#216](https://github.com/grafana/grafana-loki-datasource/pull/216))

## 13.2.3

- Chore: Update Go to 1.27.3 ([#211](https://github.com/grafana/grafana-loki-datasource/pull/211))
- Chore: Pin golangci-lint to 2.15.0 in development dependencies and CI/CD pipelines

## 13.2.2

- Fix security vulnerabilities (CVE-2026-102278, CVE-2026-102276, CVE-2026-102990) in `brace-expansion` and `basic-ftp`

## 13.2.1

- Upgrade lezer-logql ([#198](https://github.com/grafana/grafana-loki-datasource/pull/198))
- Loki: Tag Explore queries with their source ([#196](https://github.com/grafana/grafana-loki-datasource/pull/196))
- Fix security vulnerabilities (CVE-2026-84375) ([#200](https://github.com/grafana/grafana-loki-datasource/pull/200))

## 13.2.0

- Support detected field values in dashboard variables ([#177](https://github.com/grafana/grafana-loki-datasource/pull/177))
- Fix: drop query statistics from empty frames ([#192](https://github.com/grafana/grafana-loki-datasource/pull/192))
- Fix: do not keep any extra frame when the response is empty ([#193](https://github.com/grafana/grafana-loki-datasource/pull/193))
- Resolve high-severity CVEs in `golang.org/x/crypto`, `browserslist`, and `fast-uri` ([#191](https://github.com/grafana/grafana-loki-datasource/pull/191), [#129](https://github.com/grafana/grafana-loki-datasource/pull/129))

## 13.1.1

- Bump go v1.26.7 and grafana-plugin-sdk-go v0.296.4  ([#134](https://github.com/grafana/grafana-loki-datasource/pull/134))
- Chore: update lezer/logql ([#186](https://github.com/grafana/grafana-loki-datasource/pull/186))
- Removing abstraction related logic ([#182](https://github.com/grafana/grafana-loki-datasource/pull/182))
- chore: bump dependencies for vuln fixes ([#183](https://github.com/grafana/grafana-loki-datasource/pull/183))
- Tests: Update frontend datetime tests not to expect Moment internals ([#179](https://github.com/grafana/grafana-loki-datasource/pull/179))

## 13.1.0

- Persist disabled operations in Loki query builder ([#139](https://github.com/grafana/grafana-loki-datasource/pull/139))
- Bump @grafana/\* to 13.1.1 and update dependencies ([#137](https://github.com/grafana/grafana-loki-datasource/pull/137))

## 13.0.2

- Streaming key updates ([#135](https://github.com/grafana/grafana-loki-datasource/pull/135))
- Remove unused Rudderstack events ([#130](https://github.com/grafana/grafana-loki-datasource/pull/130))
- Update backend dependencies ([#120](https://github.com/grafana/grafana-loki-datasource/pull/120))
- Update frontend dependencies ([#122](https://github.com/grafana/grafana-loki-datasource/pull/122))
- Make grafanaDependency prerelease-inclusive ([#126](https://github.com/grafana/grafana-loki-datasource/pull/126))

## 13.0.1

- Bump grafana-plugin-sdk-go v0.292.2 ([#124](https://github.com/grafana/grafana-loki-datasource/pull/124))
- Pin frontend dependencies ([#121](https://github.com/grafana/grafana-loki-datasource/pull/121))
- Sync with grafana/grafana ([#115](https://github.com/grafana/grafana-loki-datasource/pull/115))

## 13.0.0

- Initial public release.

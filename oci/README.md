# OCI Monitoring exporter

This standalone exporter reads Oracle Cloud Infrastructure (OCI) Monitoring metrics and serves Prometheus text on `127.0.0.1:9108/metrics`. WhaTap OpenAgent or another Prometheus-compatible scraper can read that endpoint. It does not install an agent, change alarms, or push data.

Linux binaries are published at `https://repo.whatap.io/exporter/oci_metrics_exporter/<version>/{amd64,arm64}/oci_metrics_exporter`.

## Build and check

Use Go 1.23 or later from the `oci` directory:

```sh
go mod verify
go vet ./...
go test -race -count=1 ./...
go build -trimpath -o oci_metrics_exporter .
./oci_metrics_exporter -version
```

`./build.sh` cross-compiles static Linux binaries into `bin/amd64` and `bin/arm64`. Set `OUT_DIR` to place the binaries elsewhere. The build does not upload or install anything.

## Configure read access

1. Grant the API user only the Monitoring permissions it needs. For example, `Allow group MetricsReaders to read metrics in compartment ExampleCompartment`. Set the tenancy, user and compartment OCIDs independently. Start with a single compartment and region.
2. Register the public half of the user's API signing key with OCI. The exporter accepts an unencrypted RSA private key in PEM format (PKCS#1 or PKCS#8, at least 2048 bits). Keep it outside the checkout, owned by the user that runs the exporter, with mode `0600` or `0400`. A key that group or others can read and a symbolic link are refused. Instance principals, session tokens and passphrase-protected keys are not supported.
3. Copy [config.example.yml](config.example.yml) to a private location, replace the sample values and set `private_key_file` to an absolute path. Use a lowercase, colon-separated fingerprint. A group- or world-writable configuration file is rejected. Keep the host clock synchronized. The service needs outbound HTTPS to `telemetry.<region>.oraclecloud.com` (commercial realm).
4. As the user that runs the exporter, run the local check, then list metric names in your target region. The second command contacts OCI; the first checks syntax and parses the key, not the fingerprint match, IAM policy, connectivity or existence of any metric.

```sh
./oci_metrics_exporter -config.file /etc/oci_metrics_exporter/oci.yml -config.check
./oci_metrics_exporter -config.file /etc/oci_metrics_exporter/oci.yml -list.metrics
./oci_metrics_exporter -config.file /etc/oci_metrics_exporter/oci.yml
```

`-list.metrics` marks configured names with `*` and configured names missing from the list with `!`. Match the exact spelling and case reported by OCI. The list contains names and stream counts, not datapoint values. Review the result before enabling a scraper. Never send private keys, configuration files, signatures or raw metric output to a public issue.

## Query shape

Each `targets` item selects a namespace, one compartment, one or more regions, and one or more metrics. For the root tenancy only, `compartment_in_subtree: true` includes child compartments. Set `resource_group` to narrow a query to a named resource group. Avoid targets that overlap. A job is one region, target, metric and statistic. Duplicate jobs are rejected. The limit is 2,000 jobs per configuration, not a guarantee that all will finish within the timeout.

The example uses `oci_lbaas` and queries three metric names with five statistics per round. For instance, `HttpResponses5xx[5m].sum()` is sent with resolution `5m`, with no `grouping()` across backend sets. An example output series is:

```text
oci_lbaas_http_responses5xx_sum{region="ap-seoul-1",compartment_id="ocid1.compartment.oc1..exampleuniqueid",backend_set_name="example",lb_name="demo"} 7 1735689900000
```

Metric names use `oci_<namespace without oci_>_<snake_case metric>_<statistic>`. A leading uppercase letter inside an existing word starts another segment: `UnHealthyBackendServers` and `unhealthyBackendServers` therefore produce different names. If distinct sources would map to one metric name (for example `CPUUtilization` and `CpuUtilization` in the same namespace with the same statistic), configuration validation rejects them. The same metric in different regions or compartments is allowed. Each stream retains its region, compartment, resource group if present and normalized dimension labels. Do not add sums across different resource scopes. A 5-minute sum is a **gauge for that interval**, not a cumulative counter.

| Setting | Default | Behavior |
| --- | --- | --- |
| `collection.interval` | `5m` | Poll period, MQL interval and resolution; `1m`, `5m` or `1h` |
| `collection.delay` | `3m` | Delay before reading, `0s` to `30m` |
| `collection.timeout` | `2m` | Timeout for the whole round, `10s` to `10m` |
| `collection.max_requests_per_second` | `5` | Positive rate of at most 10. The request interval must fit in a Go duration. Canceling a wait does not consume a future slot. |
| `statistics` | `[mean]` | `mean`, `sum`, `min`, `max`, `count`, `rate` or a percentile such as `p95` or `p99.9` |

Start with a small set of metrics. At five requests per second, 600 jobs alone consume about two minutes of request slots, before network latency, throttling or retries. Prefer a timeout shorter than the interval and account for the number of streams per query. The client retries 429 and server errors up to twice and does not follow redirects. Discovery uses paginated `ListMetrics`. A paginated `SummarizeMetricsData` response is rejected to prevent publishing just the first page. Split the scope if a query exceeds service limits.

## Scrape and verify

```sh
curl -fsS http://127.0.0.1:9108/healthz
curl -fsS http://127.0.0.1:9108/metrics
```

`/healthz` is process liveness only. The exporter refreshes once at startup. Later rounds follow the clock: with the default 5-minute interval and 3-minute delay they begin at minutes 3, 8, 13 and so on, a few seconds after the query window moves. Scrapes return the cached snapshot without making OCI calls.

Every round replaces the whole snapshot, and a snapshot holds only the newest point of each stream. A point that was not scraped before the next round is lost, and no `oci_exporter_*` metric shows it. A round takes up to `collection.timeout`, so a snapshot stays up for at least `collection.interval` minus `collection.timeout`. Choose the scrape interval by what the receiving side does with a point it already has:

- Prometheus ignores it. Scrape at that minimum or more often: every 3 minutes or less with the defaults. A point is already more than 8 minutes old when it is published, outside the default 5-minute lookback, so query with `offset` or a range such as `last_over_time(...[20m])`.
- WhaTap stores every read, so a repeated point counts again in `sum_over_time`, `avg_over_time` and `count_over_time`. Scrape at exactly `collection.interval`, and start the agent so that it reads halfway between two rounds. With the defaults a round ends between minutes 3 and 5 and the next begins at minute 8, so read at about minute 6:30. OpenAgent first reads one scrape interval after it has started and connected to WhaTap, and then keeps that offset. Check the offset again after a restart or a change of its scrape configuration.

The timing above assumes that OCI has the newest point when the round runs. If a stream sometimes has none yet, its previous point is published again and the late one is never published: WhaTap then holds one point twice and misses the other. Compare the sample timestamps within one scrape. If some streams regularly lag behind the others, raise `collection.delay`.

Check all of these conditions before relying on a dashboard or alert:

- `oci_exporter_last_refresh_success` is 1 and `oci_exporter_last_refresh_timestamp_seconds` is recent. A job returning no streams is not an API error, so check the expected resource labels and `oci_exporter_streams` too.
- `oci_exporter_job_error` is 0. Jobs sharing the same region, namespace, metric and statistic share the error gauge: one failure sets it to 1. Logs identify jobs by position, not resource IDs, and say only `request failed`. Run `-list.metrics` with the same configuration to see the HTTP status and the OCI error code.
- Compare a sample's value and timestamp with the same region, dimensions, interval, resolution and statistic in OCI. Each round ends on the last interval boundary at or before `now - delay`. Only the newest point from the preceding two intervals is published, with the original UTC timestamp in milliseconds. Missing points do not become zeros; this exporter does not backfill history.
- A failed job contributes no samples. Other successful jobs remain in the new snapshot. The previous snapshot is not carried over for a failed job. Use missing-data checks separately from threshold checks.

The HTTP server does not provide authentication or TLS. Keep the default loopback listener and run the scraper on the same host. `-web.listen-address` overrides the config; do not expose a listener containing resource identifiers to an untrusted network. Stop with SIGINT or SIGTERM. Restart the exporter after changing its configuration.

## References

- [OCI API signatures](https://docs.oracle.com/en-us/iaas/Content/API/Concepts/signingrequests.htm)
- [Monitoring Query Language](https://docs.oracle.com/en-us/iaas/Content/Monitoring/Reference/mql.htm)
- [Load Balancer metrics](https://docs.oracle.com/en-us/iaas/Content/Balance/Reference/loadbalancermetrics.htm)
- [Monitoring API](https://docs.oracle.com/en-us/iaas/api/#/en/monitoring/20180401/)

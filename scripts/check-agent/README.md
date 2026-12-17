# Local check agent

Optional Python 3 standard-library agent for private heartbeat monitors. It runs
bounded read-only probes once a minute using the supplied systemd units. It opens
no listener, runs no web server, and needs no Watchlight owner password.

Keep its JSON configuration and tokens outside Git, root-owned mode 0600. Install
`agent.py` under `/usr/local/lib/watchlight-checks/`, the configuration under
`/etc/watchlight-checks/config.json`, and create `/var/lib/watchlight-checks` for
probe state. Scheduled jobs require durable receipts as described below.
Review the systemd sandbox against your chosen commands.
Only the heartbeat credential for each assigned monitor is needed on a host.

Each cycle spreads check starts across `spread_seconds` (default 60 seconds).
One shared start gate spaces every check by `spread_seconds / number_of_checks`,
with a random initial offset of up to one spacing interval. Up to four probes
may remain in flight; slow probes can extend the cycle, but queued checks never
catch up in a burst. This spaces top-level check starts, not individual requests
inside a compound probe. Zero disables pacing for explicit diagnostic runs.
Keep the systemd start timeout above the spread window plus probe/delivery time.
Probe duration metrics exclude time waiting for the start gate.

```json
{
  "endpoint": "https://status.example.com",
  "checks": [
    {
      "id": "daily-backup",
      "token": "REPLACE_WITH_A_PRIVATE_HEARTBEAT_TOKEN",
      "kind": "timestamp",
      "path": "/var/lib/backups/last-success.json",
      "field": "finished",
      "require": {"success": true},
      "max_age": 93600
    }
  ]
}
```

Each successful probe POSTs its token in the Authorization header. Failed probes POST a structured error code and, for HTTP status failures, the numeric
status. Fresh failures use the primary failure threshold, counting each distinct
received report once rather than counting repeated evaluations of that report.
Recovery thresholds also require distinct reports. Missing reports separately
expire after the freshness window. Configure `max_age` on the primary to tolerate agent scheduling and probe
runtime (five minutes is a reasonable starting point for a one-minute timer).
Probe failures log IDs and sanitized reports; delivery failures are logged separately.
Neither includes command output,
URLs, exception details or credentials. IDs must be non-secret.

Probe kinds: `docker` (all named containers running, not paused/restarting/dead,
and healthy when a Docker health check exists), `http` (method, headers, optional body/status/contains), `command`
(argv, optional timeout/contains), `timestamp` (ISO/Unix timestamp or JSON field
with required result fields), `file_age` (mtime and marker text), `systemd`
(durable successful completion plus live unit failure detection), `certificate` (verified live TLS,
minimum remaining days), `certificate_file` (local PEM remaining days), `query`
(fresh nonempty VictoriaMetrics/Prometheus vector and numeric thresholds), and
`any` (at least one successful evidence source). Query freshness should check
`time() - timestamp(metric)` explicitly to detect stopped ingestion despite query
lookback. Commands run without a shell; timed-out process groups are killed.

`endpoint_command` can resolve a changing local container endpoint. Plain HTTP
requires explicit `allow_private_http: true` and must be confined to a trusted
local/private network. HTTPS uses system certificate verification. Redirects and
environment HTTP proxies are disabled. Agent commands and configuration are
trusted operator input; do not accept them from web requests.

HTTP probes accept `timeout` in seconds (default 15) and `follow_redirects`
(default false). Enabling redirects checks the final response against the same
expected status and body condition. Use it only for trusted targets without
sensitive request headers. Heartbeat delivery always keeps redirects disabled.

Use `agent.py /path/to/config.json --dry-run` to run probes without sending any
heartbeats. Use `--validate` to reject invalid configuration without probing or
sending reports. Run `python3 -B -m unittest discover -s scripts/check-agent` for synthetic failure,
freshness, authentication and timeout checks. The agent does not schedule backups,
run restoration, renew certificates, or repair failing applications.

## Scheduled jobs: durable completion evidence

Never use boot-relative completion timestamps or replace a successful receipt
when a new job starts. A normal in-progress attempt must preserve the last
completed result and its age. Record failed attempts separately from successful
recovery points; a new local capture is not evidence of a completed upload.
Missing, failed, future-dated and overdue evidence must fail, including after a
reboot. Do not hide these failures by increasing alert delays.

Install `job-result.py` as `/usr/local/lib/watchlight-checks/job-result.py` and
create a root-owned mode-0700 `/var/lib/watchlight-checks/jobs` directory. Add
this drop-in to each monitored **Type=oneshot** service:

```ini
[Service]
ExecStopPost=/usr/bin/python3 -B /usr/local/lib/watchlight-checks/job-result.py %n /var/lib/watchlight-checks/jobs/%n.json
```

Append this hook after existing hooks. It runs for successes and failures and
atomically records the unit, last-success time, latest completion time and result.
Grant the job write access to the receipt directory if its sandbox or service
user requires it; the collector only needs read access. Keep the directory on
persistent storage. `SERVICE_RESULT` is supplied by systemd; invoking the writer
without it is rejected. Do not use this template for long-running services or
oneshot services with `RemainAfterExit=yes`.

```json
{
  "id": "scheduled-renewal",
  "token": "REPLACE_WITH_A_PRIVATE_HEARTBEAT_TOKEN",
  "kind": "systemd",
  "unit": "example-renewal.service",
  "path": "/var/lib/watchlight-checks/jobs/example-renewal.service.json",
  "max_age": 129600
}
```

Reload systemd after installing drop-ins; no job restart is needed. On migration,
while the job is inactive, `job-result.py UNIT PATH --seed` can initialize a
missing receipt from verified system-manager success/failure journal events.
It preserves the original completion times and refuses to overwrite a receipt.
If no events remain, wait for a genuine scheduled completion; never fabricate
success or run a disruptive job just to clear an alert. Ordinary checks remain
read-only. A failed attempt continues to fail during a retry until it succeeds.

`kind: systemd` without `path` is rejected, including inside `any` probes.
Validate new configurations before installation. Upload checks must refer to the
last completed off-server recovery point, not a newer local staging directory.

## One aggregate per Compose project

Use `compose` with an explicit list of required long-running services:

```json
{
  "id": "example-stack",
  "token": "REPLACE_WITH_A_PRIVATE_HEARTBEAT_TOKEN",
  "kind": "compose",
  "project": "example",
  "services": ["api", "worker", "db"]
}
```

The agent resolves current containers by Compose project/service labels on every
run, including stopped containers. Every required service must have at least one
container; all discovered replicas of those services must be running, unpaused,
not restarting/dead, and healthy whenever Docker health checks exist. Recreated
container names are discovered automatically. This checks existing replicas;
it does not verify a configured desired replica count after a replica disappears.
Keep one-shot jobs, optional profiles and deliberately stopped services outside
the required list. Review membership when adding new services: the explicit
required list is not automatically extended. Standalone containers can use the
existing `docker` probe with an explicit `containers` list.

Known container failures send a structured failure report with only names and
enumerated states. Successful checks send an empty heartbeat to clear failures.
Docker access/inspection failures send structured probe errors. All probes report
failures; expiry detects missing collector or delivery evidence.
Upgrade the primary to support structured reports before upgrading collectors;
older primaries ignore bodies and would treat a failure report as a success.
The owner dashboard shows failed members. No failure details enter public APIs.

Aggregate checks complement functional HTTP/protocol checks. A running container
without a Docker health check only proves process liveness. The agent neither
restarts containers nor changes Compose projects.

General errors carry only an enumerated code and optional numeric HTTP status.
Codes cover HTTP status, DNS, TLS, timeout, connection, content, command, stale
evidence, certificate expiry, metrics, file and unclassified probe failures.
Raw exceptions, URLs, headers, response bodies and command output are excluded.

For backup status helpers, use `kind: report` with `argv` and an optional
`timeout` (default 25 seconds). The command must exit successfully and print
`{"ok":true}` or `{"ok":false,"error":{"code":"backup_failed"}}` as JSON.
Failure codes `backup_failed`, `capture_incomplete`, `upload_missing`,
`backup_stale` and `backup_evidence_invalid` produce specific private alert
messages. The helper owns its freshness threshold; `backup_stale` means its
maximum capture age was exceeded. Both `report` and `transport` accept these
fixed codes and the existing transport error codes; unknown codes become
`probe`. Arbitrary text and extra output fields are never forwarded. Nonzero
command exits still produce `command`; an execution deadline produces `timeout`.
Deploy primary support before changing collectors to send new codes.

## Additional functional probes

- `dns_udp`: `host`, `port`, `name`; sends an A query with a random transaction ID
  and requires a matching successful, non-truncated response with an answer.
- `mqtt`: `host`, `port`, optional `username`/`password`; authenticates and performs
  a PING round trip. With `zigbee_base_topic`, it instead subscribes and requests
  Zigbee2MQTT's read-only bridge health check, requiring a fresh matching
  transaction and `healthy: true`. It does not control devices.
- `transport`: `argv`; runs the bounded Go helper in `tools/transport-probe` and
  forwards its structured error category or HTTP status. This supports real
  HTTP/3 with no TCP fallback and authenticated HTTP/HTTPS CONNECT proxies.

An `http` probe may use `container`, `network`, `port` and `path` instead of `url`.
It resolves the current Docker address each cycle without reading environment
variables. `bearer_token_file` reads an existing local token directly into the
Authorization header; credential files need not move between hosts.

## Metrics export

Optional top-level `metrics_host` and `metrics_path` enable an atomic Influx line
protocol snapshot after each completed cycle. The path must be inside the agent's
allowed writable state directory. A Telegraf `inputs.file` with `data_format =
"influx"` can ingest it through the existing host-filesystem mount.

Measurements are `watchlight_collection` (completion timestamp), `watchlight_probe`
(per-check success including delivery, and total round-trip duration), and
`watchlight_host` (kernel OOM counter and available CPU/memory/I/O pressure data).
No credentials, request URLs, response bodies or command output become labels.
Pressure metrics are omitted on kernels without the pressure interface. Kernel
OOM counters include killed child processes even when Docker's OOM flag is false.

Optional `nginx_log` aggregates a dedicated JSON-lines log with only `server`,
`status`, `bytes`, and `duration`. It reads at most 4 MiB per cycle, persists
incremental counters beside the metrics file, and emits `nginx_requests` totals
for requests, 5xx responses, bytes and duration. Configure rotation for that log.
Aggregation is diagnostic: an unread rotation tail can be missed. URLs and client
addresses must be excluded from the source log. Dry runs do not export metrics.

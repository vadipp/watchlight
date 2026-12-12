# Incoming heartbeat monitors

For services behind NAT, private Home Assistant installations, backup jobs or
anything that should report in instead of accepting probes.

```yaml
monitors:
  - id: home-assistant
    name: Home Assistant
    type: heartbeat
    public: false
    token_env: HA_HEARTBEAT_TOKEN
    interval: 30s
    timeout: 10s
    max_age: 2m
    failures: 3
    successes: 1
```

Set `HA_HEARTBEAT_TOKEN` to a unique random value on the monitoring server.
The sender uses the same value in an Authorization header:

```http
POST /api/heartbeat/home-assistant HTTP/1.1
Host: status.example.com
Authorization: Bearer <token>
```

GET is also supported with the same header. Both return HTTP 204 only after the
arrival time is committed. Tokens in URL query parameters are not supported;
URLs commonly end up in logs. Use HTTPS. Heartbeat tokens cannot access the owner
dashboard or update another monitor. An accepted request means the sender reported
in; it does not certify the sender's internal dependencies.

`max_age` is how long the most recent arrival remains valid. `interval` is how
often Watchlight evaluates that age. With the above settings and regular 60-second
pings, an outage is confirmed roughly 3–3.5 minutes after the last arrival
(2-minute age plus three failed 30-second evaluations). The first valid ping
recovers at the next evaluation. No ping after a new installation is a failure,
not an indefinitely healthy grace period. Arrival timestamps survive restarts.

For fresh reports, `failures` and `successes` count distinct reports observed by
the evaluator, not repeated assessments of the same report. Each accepted
arrival has a persisted sequence number, including arrivals within one second.
If several reports arrive between evaluations, only the latest is assessed;
earlier superseded reports do not count toward confirmation. Overdue or missing
reports continue to fail each evaluation so a stopped collector is detected.
At a one-minute report cadence, three failed reports take roughly two minutes
after the first failed report to confirm, plus evaluation scheduling delay.

## Home Assistant example

Merge these sections into existing configuration; do not duplicate existing root
keys. Store the complete `Bearer ...` string in Home Assistant's `secrets.yaml`:

```yaml
# secrets.yaml — private, never commit
watchlight_heartbeat_authorization: "Bearer <same-random-token>"
```

```yaml
rest_command:
  watchlight_heartbeat:
    url: "https://status.example.com/api/heartbeat/home-assistant"
    method: POST
    headers:
      Authorization: !secret watchlight_heartbeat_authorization
    timeout: 10

automation:
  - id: watchlight_heartbeat
    alias: Watchlight heartbeat
    triggers:
      - trigger: time_pattern
        minutes: "/1"
      - trigger: homeassistant
        event: start
    actions:
      - action: rest_command.watchlight_heartbeat
```

This is a proposed integration example, not an applied change to Home Assistant.
Validate against the installed HA version before applying. Rotate a token by
updating both ends and restarting Watchlight; do not reuse owner credentials.

REST command method, header and action syntax follow the official
[Home Assistant RESTful Command documentation](https://www.home-assistant.io/integrations/rest_command/).

## Container failure reports

A collector may POST a bounded JSON body to the same authenticated endpoint:

```json
{"failures":[{"name":"example-worker-1","status":"unhealthy"}]}
```

A fresh failure report makes the heartbeat check fail at its next scheduled
assessment, using the configured consecutive failure/recovery thresholds.
HTTP 204 acknowledges storage, including storage of a failure report; it does
not imply that the reported service is healthy. Empty legacy heartbeats or
`{"failures":[]}` clear previous failure details. If reports stop arriving,
`max_age` still applies. Details persist across restarts and appear only in the
owner API/dashboard, never public APIs or Telegram message bodies.

The body is limited to 8 KiB and 64 failures. Names accept only container/service
identity characters, up to 128 characters. States are restricted to missing,
exited, paused, restarting, dead, created, removing, unhealthy, starting and
not-running. Unknown fields, arbitrary diagnostics and malformed reports are
rejected without refreshing the heartbeat. Send names that contain no secrets.

## Probe failure reports

Other probes use the same endpoint and thresholds with an enumerated error:

```json
{"error":{"code":"http_status","http_status":500}}
```

The owner dashboard shows `HTTP 500`. Other codes are `dns`, `tls`, `timeout`,
`connection`, `content`, `command`, `stale`, `certificate_expiring`, `metric`,
`evidence`, `file`, and `probe` for an unclassified failure. Only `http_status`
accepts a numeric `http_status` (100–599). Arbitrary messages and mixed container
and probe reports are rejected. No URLs, bodies, credentials or command output
are accepted. These details have the same private visibility as container reports.

A fresh failure means the collector is reachable and the probe failed. An overdue
heartbeat means no recent report arrived; this can indicate a stopped collector
or failed delivery. Empty successful heartbeats clear the previous error. Upgrade
the primary before collectors so new reports are understood before they are sent.

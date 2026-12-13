# duller

duller keeps running Docker containers up to date. It can also wait until a new image has been out for a while before deploying it.

For each container it manages, duller does four things:

1. Checks the registry for a newer image that fits the container's tag. For example, `postgres:16` gets newer 16.x images but never 17.
2. Optionally waits until that image is at least `--min-age` old. If the newest image is too new, it picks the newest older release that qualifies.
3. Recreates the container on the new image with the same settings.
4. Rolls back to the old container if the new one doesn't start or isn't healthy.

It runs once and exits by default, so you can schedule it with cron or a systemd timer. With `--interval` it keeps running and checks on a schedule, logging when the next run is due. It works directly on a host or in a container with the Docker socket mounted.

- [Quick start](#quick-start)
- [Choosing which containers to manage](#choosing-which-containers-to-manage)
- [Configuration](#configuration)
- [How updates are chosen](#how-updates-are-chosen)
- [How updates are applied](#how-updates-are-applied)
- [Prometheus metrics](#prometheus-metrics)
- [Telegram notifications](#telegram-notifications)
- [Exit codes](#exit-codes)
- [Limitations](#limitations)

## Quick start

### Build

To build a container image, see [Run in a container](#run-in-a-container).

```sh
go build -o duller ./cmd/duller

# Static Linux binaries
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/duller-linux-amd64 ./cmd/duller
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/duller-linux-arm64 ./cmd/duller
```

### Try it with a dry run

`--dry-run` checks everything and logs what would change, but pulls nothing and touches no containers:

```sh
./duller --dry-run --all --min-age 3d
```

```
level=INFO msg="checking container" container=myapp image=ghcr.io/example/app:stable min_age=72h0m0s
level=INFO msg="tag has no version; matched it to a version tag" container=myapp ... detail="stable is 2026.12.0; looking at older releases of that version line, keeping the stable tag"
level=INFO msg="update available" container=myapp ... target=ghcr.io/example/app:stable reason="2026.11.3 was built 268h13m0s ago"
```

### Run on a host

duller talks to whatever Docker daemon your environment points at: `DOCKER_HOST`, or `/var/run/docker.sock` by default. Run it as root or as a user in the `docker` group. Registry logins come from your Docker config file (`~/.docker/config.json`, or `$DOCKER_CONFIG`). It needs the system's CA certificates to reach registries over HTTPS.

Example cron job, running every 6 hours:

```cron
0 */6 * * * /usr/local/bin/duller --config /etc/duller/config.yaml
```

### Run in a container

Build the image. It contains only the static binary and CA certificates, on `gcr.io/distroless/static`:

```sh
docker build -t duller .
# or for several platforms:
docker buildx build --platform linux/amd64,linux/arm64 -t <registry>/duller --push .
```

Run it with the Docker socket mounted:

```sh
docker run -d --name duller --restart unless-stopped \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /etc/duller/config.yaml:/config.yaml:ro \
  -e DULLER_CONFIG=/config.yaml \
  -e DULLER_INTERVAL=6h \
  duller
```

Or with Compose:

```yaml
services:
  duller:
    image: duller
    restart: unless-stopped
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - /etc/duller/config.yaml:/config.yaml:ro
      # For private registries:
      # - ~/.docker/config.json:/docker/config.json:ro
    environment:
      DULLER_CONFIG: /config.yaml
      DULLER_INTERVAL: 6h
      # DOCKER_CONFIG: /docker
      # DULLER_TELEGRAM_TOKEN: ...
```

To pull from private registries, mount your Docker `config.json` and point `DOCKER_CONFIG` at its directory, as in the commented lines above.

duller finds its own container and never updates it. If it's in a container but can't work out which one, it refuses to start rather than risk recreating itself mid-run. It also expects its own container to be on the Docker daemon it's managing.

## Choosing which containers to manage

By default duller only manages **running** containers labelled `duller.enable=true`, and ignores the rest.

```yaml
# docker-compose.yml
services:
  myapp:
    image: ghcr.io/example/app:stable
    labels:
      duller.enable: "true"
      duller.min-age: 7d
```

With `--all` it manages every running container. `duller.enable=false` (or `enable: false` in the config file) still opts a container out.

These containers are always left alone:
- containers pinned to a digest (`image@sha256:…`) or to a bare image ID
- duller's own container

## Configuration

Settings come from four places. Higher in this list wins:

1. Command-line flags
2. `DULLER_*` environment variables. Each flag has one, named in upper case with underscores: `--min-age` is `DULLER_MIN_AGE`, `--telegram-chat-id` is `DULLER_TELEGRAM_CHAT_ID`.
3. A config file (`--config` or `DULLER_CONFIG`)
4. Built-in defaults

For one container, its labels win over its entry in the config file's `containers:` section, which wins over the global settings.

Durations accept Go syntax (`90m`, `72h`) plus days and weeks (`3d`, `1.5d`, `2w`).

### Flags

| Flag | Default | Description |
|---|---|---|
| `--config` | | YAML (or JSON) config file. |
| `--min-age` | none | Minimum time since an image was built before it is deployed. With none, updates happen as soon as a newer image exists. |
| `--all` | `false` | Manage every running container, not only those labelled `duller.enable=true`. |
| `--dry-run` | `false` | Report what would be updated without changing anything. |
| `--interval` | none | Repeat every interval instead of running once. |
| `--cleanup` | `false` | Remove the old image after a successful update. |
| `--keep-anonymous-volumes` | `false` | Update containers that have anonymous volumes, reattaching those volumes. Without it, such containers are skipped. See [anonymous volumes](#anonymous-volumes). |
| `--discard-anonymous-volumes` | `false` | Update containers that have anonymous volumes, giving the new container fresh ones and deleting the old ones after a successful update. Their contents are lost. |
| `--rollback` | `true` | Restore the old container if the new one fails to start or become healthy. With `--rollback=false`, the new container is left in place. See [Disabling rollback](#disabling-rollback). |
| `--health-timeout` | `30s` | How long a new container has to become healthy, or, without a healthcheck, must stay running. A healthcheck that probes too rarely to answer in time extends it automatically (see [How updates are applied](#how-updates-are-applied)). |
| `--log-format` | `text` | `text` or `json`. |
| `--log-level` | `info` | `debug`, `info`, `warn` or `error`. `debug` also lists the containers being ignored. |
| `--metrics-addr` | | Serve Prometheus metrics at `http://<addr>/metrics`, e.g. `:9090`. Requires `--interval`. |
| `--metrics-file` | | Write Prometheus metrics to this file after each run. |
| `--telegram-chat-id` | | Telegram chat to send messages to. |
| `--telegram-dry-run` | `false` | On dry runs, also send the updates that would be made. |

The Telegram bot token has no flag, so it never shows up in `ps`. Set it with `DULLER_TELEGRAM_TOKEN` or `telegram.token` in the config file.

### Container labels

| Label | Description |
|---|---|
| `duller.enable` | `true` to manage this container, `false` to opt out even with `--all`. |
| `duller.min-age` | Overrides the global minimum age for this container, e.g. `7d`. |
| `duller.constraint` | Which versions are allowed, e.g. `">=16.2 <18"`. Defaults to the current major version. See [Version scope](#version-scope). |
| `duller.keep-anonymous-volumes` | `true` or `false`; overrides `--keep-anonymous-volumes` for this container. |
| `duller.discard-anonymous-volumes` | `true` or `false`; overrides `--discard-anonymous-volumes` for this container. |
| `duller.rollback` | `true` or `false`; overrides `--rollback` for this container. |
| `duller.health-timeout` | Overrides `--health-timeout` for this container, e.g. `3m` for an app that runs migrations on start. Healthcheck timing still extends it if needed. |
| `duller.tag-scheme` | Forces a tag format: `linuxserver`, `hotio` or `default`. Normally guessed from the image name. See [Tag formats](#tag-formats). |

An invalid label value makes that container fail with an error naming the label.

### Config file

The file uses the same names as the flags. Unknown keys and invalid values stop duller at startup, naming the key and line. JSON files work too. See [`config.example.yaml`](config.example.yaml).

```yaml
min-age: 3d
all: false
interval: 6h
# dry-run, cleanup, keep-anonymous-volumes, discard-anonymous-volumes, rollback, health-timeout, log-format, log-level

metrics:
  addr: ":9090"
  file: /var/lib/node_exporter/textfile/duller.prom

telegram:
  chat-id: 123456789
  token: "123456:ABC..."   # keep the file readable only by duller's user; DULLER_TELEGRAM_TOKEN wins if set
  dry-run: false

# Per-container settings, by container name. Labels on the container win.
containers:
  myapp:
    min-age: 7d
  postgres:
    constraint: ">=16 <18"
    keep-anonymous-volumes: true
  legacy-app:
    enable: false
```

## How updates are chosen

### Version tags

duller reads tags as a version plus an optional variant:

| Tag | Version | Variant |
|---|---|---|
| `16` | 16 | |
| `16.2-alpine` | 16.2 | `alpine` |
| `v1.2.3` | 1.2.3 | |
| `2026.12.0` | 2026.12.0 | |
| `latest`, `stable` | none | |

This table is the `default` [tag format](#tag-formats); linuxserver and hotio tags are read with their own rules. The variant is kept fixed: `16-alpine` only moves to other `-alpine` tags. Tags like `1.2.3-rc1` are treated as their own variant, so a stable release never moves onto a release candidate.

Where the version number sits decides which images duller considers, newest first:

1. **Higher versions of the same form** within the allowed scope: `16.2.1` → `16.2.3` → `16.4.0`, or `4.0.19.2990-ls320` → `4.0.20.3014-ls5`. The container is recreated with the new tag.
2. **The current tag's latest image**, in case it was rebuilt.
3. **More specific versions under the current tag:** `16` → `16.4.1`, `16.4`, `16.3.2`… The container keeps its `postgres:16` tag but runs the older image. Once the current `16` image is old enough, the next run picks it up.

The first image that is old enough wins. The search stops at the image already running. Under the same tag, duller never moves to an image built earlier than the one running. A higher version number counts as an upgrade even if it was built earlier, for example a backported patch release.

### Version scope

By default a container stays within its current major version: `postgres:16` and `postgres:16.2.1` never move to 17. Use `duller.constraint` to change this, with space- or comma-separated comparisons (`>=`, `>`, `<=`, `<`, `=`):

```yaml
labels:
  duller.constraint: ">=16 <18"   # allow 16.x and 17.x
```

### Tags without a version (`latest`, `stable`)

These update once the tag's current image is old enough. If it's too new, duller works out which release the tag points to now and falls back to an older one:

1. It reads the repository's tags using each [tag format](#tag-formats) and groups them into release lines (e.g. linuxserver's stable vs `develop` vs `nightly`).
2. It checks the newest tags of each line, biggest lines first, for one with the same digest, e.g. "`latest` is `4.0.20.3014-ls7` (linuxserver scheme)". That's at most 30 lookups.
3. It looks at older releases in that line only, up to 30 of them: `4.0.20.3014-ls6`, …, `4.0.19.…`
4. It deploys the newest one that is old enough and newer than what's running, keeping the container on `:latest`.

This is logged as `tag has no version; matched it to a version tag`. If no version tag shares the digest, or the repository has no version tags at all, duller says so and waits. Such images update once `latest` itself reaches `--min-age`. An image rebuilt more often than that will keep waiting.

### Tag formats

Publishers name their tags differently, so duller knows several formats ("schemes"):

| Scheme | Examples | Release lines | Ignored |
|---|---|---|---|
| `linuxserver` | `4.0.9.2244-ls257`, `v4.0.0-ls239`, `4.1.4-r0-ls372` | main, plus word prefixes such as `develop-`, `nightly-`, `preview-` | `version-…` and per-architecture (`amd64-…`) copies |
| `hotio` | `release-1.6.2`, `nightly-1.6.3` | the word prefix (`release`, `nightly`) | commit and beta tags |
| `default` | `16`, `16.2-alpine`, `v1.2.3`, `2026.12.0` | one per variant (`alpine`, …) | |

- linuxserver's `-lsNNN` is a rebuild counter: builds of the same version are ordered by it, newest first. When matching `latest`, every build of the newest version is checked, since the counter sometimes restarts.
- Schemes suggested by the image name (`linuxserver/` → `linuxserver`, `hotio/` → `hotio`) are tried first, then the others, with `default` last.
- Force one with the `duller.tag-scheme` label or `tag-scheme:` under the container in the config file.

### Image age

An image's age comes from its build time, read from the image config's `created` field or, failing that, the `org.opencontainers.image.created` annotation. Build times before 2000 count as unknown; reproducible builds often set them to the Unix epoch. With a minimum age, images of unknown age are never deployed. Without one, they are.

## How updates are applied

1. Pull the target image by digest and tag it locally under the container's image name, so `docker ps` stays readable.
2. Rebuild the container's settings from `docker inspect`:
   - Everything you set is kept: ports, mounts, networks, environment, labels, restart policy, and so on.
   - Settings that came from the old image's own defaults (environment variables, command, entrypoint, working directory, user, labels, exposed ports, volume paths, healthcheck, stop signal) are dropped, so the new image's defaults apply.
   - Static IPs and network aliases are kept. Automatically assigned IPs and MAC addresses are reassigned.
3. Rename the old container to `<name>-duller-old-<unix time>` and stop it.
4. Create and start the new container under the original name, then wait up to `--health-timeout` for it to become healthy (or, without a healthcheck, to stay running). Docker only marks a container healthy after a probe succeeds, so if the container's healthcheck can't answer in that time, duller waits for start period + interval + probe timeout + 10s instead. For example, a check every 3 minutes with a 15s start period and 10s timeout gets 3m35s. This is logged as `waiting longer for the healthcheck`.
5. On success, remove the old container (and its image, with `--cleanup`). On failure, remove the new container, rename the old one back and start it.

### Disabling rollback

With `--rollback=false` (or `rollback: false` in the config file, or the label `duller.rollback=false` on one container), a new container that fails to start or become healthy is left in place so you can inspect it, for example with `docker logs`. The old container is kept, stopped, as `<name>-duller-old-<unix time>`. To go back to it, remove the new container, rename the old one back and start it.

Failures before the new container exists (stopping the old one, creating the new one) still restore the old container, since otherwise nothing would be running.

A failure without rollback still counts as `failed` in the metrics (`duller_container_state` and `duller_updates_total{result="failed"}`), and sends a Telegram message saying what was left behind:

```
❌ web (app:1): update failed: rollback disabled: new container left in place, old container kept stopped as web-duller-old-1764901234: new container is unhealthy
```

### Recreated containers

A recreated container is a new container. Anything written inside it rather than to a volume or bind mount is lost, along with its `docker logs` history. duller writes no labels or other metadata to containers.

### Anonymous volumes

Anonymous volumes are the ones Docker creates for an image's `VOLUME` paths, or for `-v /path`, when you don't name them. A plain recreate would give the new container empty ones. So by default duller **skips** containers that have anonymous volumes and logs a warning. Turn on `--keep-anonymous-volumes`, or label the container `duller.keep-anonymous-volumes=true`, to update it with those volumes reattached at the same paths.

For volumes whose contents don't matter, such as caches, use `--discard-anonymous-volumes` or the label `duller.discard-anonymous-volumes=true` instead:

- The new container gets fresh anonymous volumes, which Docker fills from the new image as on a first `docker run`.
- Once the new container is healthy, the old one is removed together with its anonymous volumes. Named volumes and bind mounts are never deleted, and carry over as usual.
- If the update fails, nothing is deleted. A rollback restarts the old container with its volumes, and with rollback disabled, the old container is kept stopped with them.
- duller logs `discarding anonymous volumes` with their paths before updating.

Anything written to those paths is lost at every update, so check first which paths they are:

```
docker inspect <container> --format '{{range .Mounts}}{{.Type}} {{.Name}} -> {{.Destination}}{{"\n"}}{{end}}'
```

`volume` entries with a long random hex name are anonymous. Keeping and discarding can't both be on for a container; that's reported as a failure for it.

### Containers that depend on others

If another container (running or not) refers to this one by ID or name, recreating it would break that container. Ways of referring to it:
- `network_mode: container:<this>` (or `service:` in Compose)
- shared IPC or PID namespaces
- `--volumes-from`
- `--link`

When such a container needs an update, duller reports a failure listing its dependents instead of updating it.

### Docker Compose

Compose's labels are kept, so Compose still recognises recreated containers. If duller moves a pinned tag (e.g. `16.2.1` → `16.2.3`), the next `docker compose up` puts the container back on the tag in your compose file. Floating tags such as `16` or `stable` avoid this.

## Prometheus metrics

See [METRICS.md](METRICS.md) for every metric in detail, with example queries and alerts.

A single run exits before Prometheus could scrape it, so there are two ways to export metrics:

- `--metrics-addr :9090` serves `/metrics`. Requires `--interval`.
- `--metrics-file <path>` writes the metrics after each run, in either mode, for [node_exporter's textfile collector](https://github.com/prometheus/node_exporter#textfile-collector).

| Metric | Type | Description |
|---|---|---|
| `duller_container_state{container,image,state}` | gauge | 1 for the container's current state: `up_to_date`, `deferred`, `update_available`, `skipped` or `failed`. |
| `duller_container_image_age_seconds{container,image}` | gauge | Age of the image the container runs, from its build time. |
| `duller_updates_total{container,result}` | counter | Update attempts by result: `updated`, `failed`, `rolled_back`. Counts since the process started. |
| `duller_last_run_timestamp_seconds` | gauge | When the last run started. |
| `duller_last_run_success` | gauge | 1 if the last run had no failures. |
| `duller_last_run_duration_seconds` | gauge | How long the last run took. |
| `duller_last_run_completed_timestamp_seconds` | gauge | When the last run finished. |
| `duller_next_run_timestamp_seconds` | gauge | When the next run is due. Only with `--interval`. |

Only managed containers appear. Containers that go away disappear from the metrics. If a run can't list containers at all, the previous per-container values are kept and `duller_last_run_success` drops to 0.

Example alerts:

```yaml
- alert: DullerFailing
  expr: duller_last_run_success == 0
- alert: DullerNotRunning
  expr: time() - duller_last_run_timestamp_seconds > 2 * 6 * 3600   # with a 6h schedule
- alert: DullerOverdue   # --interval mode: the next run should have happened by now
  expr: time() > duller_next_run_timestamp_seconds + 15 * 60
- alert: DullerContainerSkipped
  expr: duller_container_state{state="skipped"} == 1
```

## Telegram notifications

Set a bot token and a chat ID: `DULLER_TELEGRAM_TOKEN` (or `telegram.token`) and `--telegram-chat-id` (or `DULLER_TELEGRAM_CHAT_ID` / `telegram.chat-id`). Setting only one of the two is an error.

duller sends at most one message per run, and only when something was updated, rolled back or failed:

```
✅ myapp updated: ghcr.io/example/app:stable 2026.11.3 → 2026.12.0, built 4d ago

✅ db updated: postgres:16.3 (was postgres:16.2) 16.2 → 16.3, built 3h ago

↩️ web update to app:1.1 failed, old container restored: new container is unhealthy

❌ api (api:2): check failed: …

🚨 duller run failed: list containers: …
```

- Containers that are up to date, waiting or skipped don't trigger a message.
- Failures are reported on every run until they are fixed.
- Problems that stop duller from starting (no Docker connection, own container not found) send a "could not start" message.
- The "from" version comes from the image's `org.opencontainers.image.version` label or from its tag.
- If a message can't be sent, the error is logged and the run carries on.
- With `--dry-run --telegram-dry-run`, "🔎 would update" lines are sent too, which is handy for testing the setup.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Success, including nothing to update. Also returned when interrupted. |
| `1` | At least one container failed to check or update, or the run couldn't complete. With `--interval`, failures are logged and the next run goes ahead anyway. |
| `2` | Bad configuration, or startup failed: no Docker connection, own container not found, metrics address unavailable. |

## Limitations

- **Docker Hub limits:** reading an image's build time downloads image details, which Docker Hub counts toward its pull limits. This only happens when a newer image exists; an up-to-date container costs a tag listing plus cheap digest checks.
- **No history between runs:** duller keeps no state. For tags without a version, it can only find older releases through the publisher's version tags.
- **After a rollback:** the local tag (e.g. `postgres:16`) stays pointed at the new image, while the restored container keeps running its old image. The next run tries again.
- **Self-updates:** duller never updates its own container.
- **Remote Docker from a container:** running duller in a container against a different machine's Docker (`DOCKER_HOST`) isn't supported, because it can't find its own container there.

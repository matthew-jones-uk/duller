# duller metrics

duller exports Prometheus metrics in one of two ways:

- `--metrics-addr :9090` serves them at `/metrics`. This needs `--interval`, because a single run exits before it could be scraped.
- `--metrics-file <path>` writes them to a file after every run, for node_exporter's textfile collector.

duller uses its own metrics registry, so there are no Go runtime or process metrics (`go_*`, `process_*`), only the ones below.

## Which containers appear

Per-container metrics cover only the containers duller **manages** on that run:

- containers labelled `duller.enable=true`, or every container with `--all`;
- **not** containers opted out with `duller.enable=false`;
- **not** containers pinned to a digest (`image@sha256:…`) or to an image ID;
- **not** duller's own container.

Containers skipped because they have anonymous volumes *are* included, with state `skipped`.

Each run replaces the per-container metrics, so a container that stops being managed, or stops running, disappears from them. The one exception is a run that can't list containers at all, for example because Docker is unreachable: the previous run's per-container values are kept, and `duller_last_run_success` drops to 0.

## Per-container metrics

### `duller_container_state`

Gauge. Labels: `container`, `image`, `state`.

The container's state after the last run. Each managed container has one series per state: the current state has value `1` and the others `0`.

| `state` | Meaning |
|---|---|
| `up_to_date` | Already on the newest eligible image, or was successfully updated during this run. |
| `deferred` | Newer images exist, but none is old enough yet (`--min-age`). |
| `update_available` | An update was found but not applied, because this was a `--dry-run`. |
| `skipped` | Not updated because it has anonymous volumes and neither keeping (`duller.keep-anonymous-volumes`) nor discarding (`duller.discard-anonymous-volumes`) them is turned on. |
| `failed` | Something went wrong. See below. |

`failed` covers:
- invalid `duller.*` labels or config entries for the container;
- the registry check failing (e.g. an auth or network error);
- an update being refused because other containers depend on this one (shared network, `--volumes-from`, `--link`);
- an update failing and being rolled back;
- an update failing with rollback disabled, leaving the new container in place.

`image` is the container's image reference **at the start of the run**, as written in its config, e.g. `postgres:16.2`. If the run moved it to a different tag (`postgres:16.3`), the next run reports the new reference.

### `duller_container_image_age_seconds`

Gauge. Labels: `container`, `image`.

Age of the image the container runs after the last run, from the image's build time (its config's `created` field, or the `org.opencontainers.image.created` annotation). After a successful update, it's the age of the new image.

- The value is **calculated once per run** and doesn't increase between runs. For the current age, add the time since the run finished: `duller_container_image_age_seconds + on() group_left (time() - duller_last_run_completed_timestamp_seconds)`.
- There's no series for a container whose image build time is unknown, or set before 2000 as reproducible builds often do.

### `duller_updates_total`

Counter. Labels: `container`, `result`.

Update attempts, counted from when the duller process started.

| `result` | Meaning |
|---|---|
| `updated` | The container was recreated on a newer image. |
| `rolled_back` | The update failed and the old container was restored. |
| `failed` | An update was found but couldn't be applied: pulling the image failed, the update was refused because of dependent containers, it failed with rollback disabled, or it failed and the old container couldn't be restored. |

Only containers where an update was actually found count. Checks that fail before an update is found (e.g. registry errors) show in `duller_container_state{state="failed"}` but not here.

- A series appears the first time it's incremented, so a container that has never been updated has no series. Use `or vector(0)` / `increase()` as usual.
- With `--metrics-file` and no `--interval`, each run is a new process, so the counter only ever shows that one run (0 or 1). Use `duller_container_state` for alerting in that mode.

## Run metrics

| Metric | Type | Meaning |
|---|---|---|
| `duller_last_run_timestamp_seconds` | gauge | When the last run **started** (Unix time). |
| `duller_last_run_completed_timestamp_seconds` | gauge | When the last run **finished** (Unix time). |
| `duller_last_run_duration_seconds` | gauge | How long the last run took. Mostly registry lookups; a jump usually means a slow or rate-limiting registry. |
| `duller_last_run_success` | gauge | `1` if the last run completed with no failed or rolled-back containers, `0` otherwise, including when the run couldn't complete at all (Docker unreachable, own container not found). Deferred and skipped containers don't count as failures. |
| `duller_next_run_timestamp_seconds` | gauge | When the next run is due (Unix time). **Only with `--interval`**, and only after the first run finishes. |

With `--metrics-addr`, the endpoint is up from startup, but the run metrics read `0` and there are no per-container series until the first run finishes, usually within a minute or two. A duller that fails at startup (bad config, no Docker connection) exports nothing and exits with code 2. It also sends a Telegram message if Telegram is set up.

## Example queries

```promql
# Containers currently failing
duller_container_state{state="failed"} == 1

# Containers waiting on --min-age
duller_container_state{state="deferred"} == 1

# Images older than 90 days
duller_container_image_age_seconds > 90 * 86400

# Updates in the last week, per container
increase(duller_updates_total{result="updated"}[7d])

# Seconds until the next run
duller_next_run_timestamp_seconds - time()
```

## Example alerts

```yaml
groups:
  - name: duller
    rules:
      # The last run had failures, or couldn't complete
      - alert: DullerRunFailed
        expr: duller_last_run_success == 0

      # A specific container is failing (more detail than DullerRunFailed)
      - alert: DullerContainerFailed
        expr: duller_container_state{state="failed"} == 1

      # A container is being skipped (anonymous volumes)
      - alert: DullerContainerSkipped
        expr: duller_container_state{state="skipped"} == 1

      # --interval mode: a run should have happened by now (duller stuck or dead)
      - alert: DullerOverdue
        expr: time() > duller_next_run_timestamp_seconds + 15 * 60

      # Any mode: no run for longer than expected (adjust to your schedule)
      - alert: DullerNotRunning
        expr: time() - duller_last_run_completed_timestamp_seconds > 2 * 6 * 3600

      # The metrics have disappeared entirely (scrape failing / container gone)
      - alert: DullerAbsent
        expr: absent(duller_last_run_timestamp_seconds)
        for: 30m
```
